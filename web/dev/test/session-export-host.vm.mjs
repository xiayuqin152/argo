// 纯内存执行完整生产模块；DOM、fetch 与原生接收端均为合成替身。
import fs from 'node:fs';
import path from 'node:path';
import vm from 'node:vm';
import assert from 'node:assert/strict';
import { webcrypto, createHash } from 'node:crypto';
import { fileURLToPath } from 'node:url';

const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '../../..');
const A = 'scout-host-a', B = 'scout-host-b';
const marker = 'SYNTHETIC_HOST_A_PRIVATE_GOAL';
const results = [], sources = {};
const deferred = () => {
  let resolve, reject;
  const promise = new Promise((a, b) => { resolve = a; reject = b; });
  return { promise, resolve, reject };
};

async function fixture(mode, entry = 'session-export.js') {
  const timers = new Set(), requests = [], messages = [], modals = [];
  const agentRead = deferred(), agentAnswer = deferred();
  const writeRead = deferred(), writeAnswer = deferred(), opened = deferred(), deleted = deferred();
  const dirRead = deferred(), dirAnswer = deferred();
  let host;
  const view = { engine: 'claude', title: 'Synthetic export',
    ...(mode.startsWith('summary') ? { run: 'synthetic-run' } : {}),
    turns: [{ offset: 1, prompt: marker, items: [{ role: 'assistant', text: 'Synthetic reply' }] }] };
  const detail = { title: 'Synthetic export', userTurns: [{ text: marker }], changes: [] };
  const response = (body) => ({ ok: true, status: 200, headers: new Headers(), text: async () => JSON.stringify(body) });
  const h = (selector, ...args) => {
    const el = { selector, children: [], value: '', dataset: {}, attrs: {},
      addEventListener() {}, setAttribute(k, v) { this.attrs[k] = v; },
      removeAttribute(k) { delete this.attrs[k]; },
      replaceChildren(...items) { this.children = items; }, append(...items) { this.children.push(...items); },
      setSelectionRange() {}, remove() {} };
    for (const item of args) {
      if (item && typeof item === 'object' && !item.selector && !Array.isArray(item)) Object.assign(el, item);
      else if (item != null) el.children.push(item);
    }
    return el;
  };
  const noop = () => {};
  const listeners = new Map();
  const bus = { on(name, fn) { if (!listeners.has(name)) listeners.set(name, []); listeners.get(name).push(fn); return noop; },
    emit(name, value) { for (const fn of listeners.get(name) || []) fn(value); } };
  const sandbox = {
    console, URL, URLSearchParams, Headers, AbortController, AbortSignal, TextDecoder, TextEncoder,
    performance, crypto: webcrypto,
    setTimeout(fn, ms) { const id = setTimeout(() => { timers.delete(id); fn(); }, ms); timers.add(id); return id; },
    clearTimeout(id) { timers.delete(id); clearTimeout(id); },
    window: { addEventListener: noop, loomNative: { hostID: 'self' },
      loom: { shell: { build: 9999, caps: ['file.download', 'file.download.dir'] } },
      webkit: { messageHandlers: { loom: { postMessage: (m) => messages.push(m) } } } },
    document: { addEventListener: noop },
    fetch: async (url, init) => {
      const req = { url, method: init.method, body: init.body ? JSON.parse(init.body) : null };
      requests.push(req);
      const leaf = url.replace(/^\/api\/hosts\/[^/]+/, '/api');
      if (leaf.split('?')[0].endsWith('/export') && init.method === 'GET') return response(view);
      if (leaf.split('?')[0] === '/api/agents/synthetic-run') {
        agentRead.resolve();
        if (mode === 'summary-host-switch' || mode === 'summary-workspace-switch') await agentAnswer.promise;
        return response(detail);
      }
      if (leaf === '/api/redact') return response({ text: req.body.text });
      if (leaf === '/api/exports' && init.method === 'POST') {
        writeRead.resolve();
        if (mode === 'save-switch') await writeAnswer.promise;
        return response({ path: '/synthetic/shared/exports/conversation.md' });
      }
      if (leaf.startsWith('/api/exports?') && init.method === 'DELETE') { deleted.resolve(req); return response({}); }
      if (leaf.startsWith('/api/download/dir/plan?')) {
        dirRead.resolve();
        if (mode === 'path-dir-switch') await dirAnswer.promise;
        return response({ name: 'synthetic.zip', files: 2, bytes: 14, skipped: 0 });
      }
      throw new Error(`Unexpected offline request: ${init.method} ${url}`);
    },
  };
  const context = vm.createContext(sandbox);
  const app = { wsId: 'synthetic-shared-ws' };
  const synthetic = {
    'util.js': { h, bus, paintTimes: noop, basename: (p) => p.split('/').at(-1), dirname: (p) => p.split('/').slice(0, -1).join('/'), isMac: () => true, asset: (p) => p, ensureStylesheet: noop },
    'state.js': { app,
      focusRef: () => ({ hostID: host.activeHostID(), wsID: app.wsId }),
      stillFocused: (ref) => !!ref && ref.hostID === host.activeHostID() && ref.wsID === app.wsId },
    'ui.js': {
      toast: noop, toastError: noop, contextMenu: noop, confirmDialog: async () => true,
      modal: (options) => {
        const ended = deferred();
        modals.push({ ...options, host: host.activeHostID(), close: () => ended.resolve(null) });
        opened.resolve(modals.at(-1));
        if (mode.startsWith('summary')) ended.resolve(null);
        return ended.promise;
      },
    },
    'page-key.js': { keyHeaders: (x) => x || {}, keyURL: (x) => x },
    'link.js': { linkState: () => null, linkUnknown: () => false, waitLinkLive: async () => true },
    'reconnect-policy.js': { MAX_RECONNECT_FAILURES: 2, STABLE_CONNECTION_MS: 1000,
      ReconnectCycle: class {}, connectionSummary: () => ({ state: 'ok' }) },
    'host-auth.js': { clearAuthFailed: noop, reportUnauthorized: noop },
    'disk-banner-model.js': { isDiskCode: () => false },
    'tz.js': { pageZone: () => 'UTC' },
    'repo-import-model.js': { readRepoStream: noop },
    'agentstate.js': { acknowledgeWaiting: noop },
    'time-text.js': { fullText: () => '2026-11-15 12:00', whenText: () => '', setUserZone: noop, userZone: () => 'UTC' },
    'perf.js': { count: noop },
    'link-routing.js': { isHttpUrl: () => false },
    'drop-format.js': { vscodePaths: () => [], safeForTerminal: () => true },
    'path-menu-model.js': { skippedText: () => '', relativePath: () => null, peekWindow: () => ({}), dirZipURL: () => '/api/download/dir', dirConfirmText: () => '' },
    'caps.js': { hasCap: () => false, CAP: {} },
    'images-model.js': { fileURL: () => '/api/download' },
    'file-links.js': { openLocalPath: noop },
    'file-read.js': { readRange: noop, lines: noop },
    'open-in-app.js': { openInAppItems: () => [] },
    'clipboard.js': { copyText: noop },
    'error-detail.js': { errorView: noop },
    'xfer-format.js': { FILE_TRANSFER_MIME: 'synthetic', dragReference: noop, readRemoteDrag: noop,
      sourceFiles: noop, resultFiles: noop, transferPercent: noop },
  };
  const allowed = new Set(['session-export.js', 'api.js', 'terminal-focus.js', 'host-client.js', 'bridge.js', 'xfer.js', 'path-menu.js',
    'session-export-model.js', 'worksummary-model.js', 'changes-model.js', 'agentrail-model.js', 'waiting-seen-reads.js']);
  const modules = new Map();
  function load(name) {
    if (modules.has(name)) return modules.get(name);
    let m;
    if (synthetic[name]) {
      const values = synthetic[name];
      m = new vm.SyntheticModule(Object.keys(values), function () {
        for (const [key, value] of Object.entries(values)) this.setExport(key, value);
      }, { context, identifier: name });
    } else {
      assert.ok(allowed.has(name), `Unexpected product dependency: ${name}`);
      const rel = `web/js/${name}`, source = fs.readFileSync(path.join(root, rel), 'utf8');
      sources[rel] = createHash('sha256').update(source).digest('hex');
      m = new vm.SourceTextModule(source, { context, identifier: name });
    }
    modules.set(name, m);
    return m;
  }
  const module = load(entry);
  await module.link((specifier) => load(path.basename(specifier)));
  await module.evaluate();
  host = modules.get('host-client.js').namespace;
  host.setHostDirectory([{ id: A, kind: 'remote' }, { id: B, kind: 'remote' }]);
  host.setActiveHost(A);
  const closeDialogs = () => { for (const modal of modals) modal.close(); };
  const changeHost = () => { host.setActiveHost(B); closeDialogs(); bus.emit('host', B); };
  const changeWorkspace = () => { app.wsId = 'synthetic-other-ws'; closeDialogs(); bus.emit('workspace'); };
  return { requests, messages, modals, agentRead, agentAnswer, writeRead, writeAnswer, dirRead, dirAnswer, opened, deleted,
    changeHost, changeWorkspace, namespace: module.namespace,
    downloadToMac: modules.get('xfer.js').namespace.downloadToMac,
    open: (ws = 'synthetic-shared-ws') => module.namespace.openSessionExport({ ws, session: { id: 'synthetic-session', engine: 'claude' } }),
    answerDownload() {
      const m = messages.find((m) => m.type === 'fileDownload');
      assert.ok(m, 'Native download must have been submitted');
      sandbox.window.loomFileTransfer.receive({ id: m.id, phase: 'cancelled' });
    },
    close: () => { closeDialogs(); for (const id of timers) clearTimeout(id); timers.clear(); },
  };
}

async function check(name, run) {
  await run();
  results.push({ case: name, ok: true });
}

await check('summary-control', async () => {
  const f = await fixture('summary-control');
  try {
    await f.open();
    const r = f.requests.find((r) => r.url.endsWith('/redact'));
    assert.ok(r?.body.text.includes(marker));
    assert.equal(r.url, `/api/hosts/${A}/redact`);
    assert.equal(f.modals[0]?.host, A);
  } finally { f.close(); }
});

await check('summary-host-switch', async () => {
  const f = await fixture('summary-host-switch');
  try {
    const pending = f.open();
    await f.agentRead.promise;
    f.changeHost();
    f.agentAnswer.resolve();
    await pending;
    const r = f.requests.find((r) => r.url.endsWith('/redact'));
    assert.equal(r?.url, `/api/hosts/${A}/redact`, 'A 的摘要只能在 A 脱敏');
    assert.ok(r.body.text.includes(marker));
    assert.equal(f.modals.length, 0, '迟到预览不能出现在 B');
    assert.ok(f.requests.every((r) => r.url.startsWith(`/api/hosts/${A}/`)));
  } finally { f.close(); }
});

await check('summary-workspace-switch', async () => {
  const f = await fixture('summary-workspace-switch');
  try {
    const pending = f.open();
    await f.agentRead.promise;
    f.changeWorkspace();
    f.agentAnswer.resolve();
    await pending;
    assert.equal(f.modals.length, 0, '同 host 切换 workspace 也不显示迟到预览');
    assert.ok(f.requests.every((r) => r.url.startsWith(`/api/hosts/${A}/`)));
  } finally { f.close(); }
});

await check('history-resource-workspace-control', async () => {
  const f = await fixture('history-control');
  try {
    const pending = f.open('history-resource-ws');
    await f.opened.promise;
    assert.equal(f.modals[0]?.host, A, '历史库可导出非当前 workspace 的资源');
    assert.ok(f.requests[0].url.includes('ws=history-resource-ws'));
    f.modals[0].close();
    await pending;
  } finally { f.close(); }
});

for (const mode of ['download-control', 'save-switch', 'cleanup-switch']) {
  await check(mode, async () => {
    const f = await fixture(mode);
    try {
      const pending = f.open();
      const dialog = await f.opened.promise;
      const save = dialog.buttons.find((b) => b.primary).onClick();
      await f.writeRead.promise;
      if (mode === 'save-switch') { f.changeHost(); f.writeAnswer.resolve(); }
      await save;
      const download = f.messages.find((m) => m.type === 'fileDownload');
      assert.ok(download);
      if (mode === 'cleanup-switch') f.changeHost();
      f.answerDownload();
      const cleanup = await f.deleted.promise;
      assert.equal(download.hostID, A);
      assert.equal(cleanup.url.split('/')[3], A);
      assert.ok(f.requests.every((r) => r.url.startsWith(`/api/hosts/${A}/`)), 'B 的同路径导出不能成为清理目标');
      dialog.close();
      await pending;
    } finally { f.close(); }
  });
}

await check('path-file-control', async () => {
  const f = await fixture('path-file-control', 'path-menu.js');
  try {
    f.namespace.downloadFile({ hostID: A, ws: 'synthetic-shared-ws', path: '/synthetic/report.txt' });
    const download = f.messages.find((m) => m.type === 'fileDownload');
    assert.equal(download?.hostID, A);
    f.answerDownload();
    await Promise.resolve();
  } finally { f.close(); }
});

await check('path-dir-switch', async () => {
  const f = await fixture('path-dir-switch', 'path-menu.js');
  try {
    const pending = f.namespace.downloadDir({ hostID: A, ws: 'synthetic-shared-ws', path: '/synthetic/dir' });
    await f.dirRead.promise;
    f.changeHost();
    f.dirAnswer.resolve();
    await pending;
    const download = f.messages.find((m) => m.type === 'fileDownload');
    assert.equal(download?.hostID, A, '目录规划返回后仍下载来源 host');
    assert.equal(download.dir.files, 2);
    assert.equal(download.dir.bytes, 14);
    assert.ok(f.requests.every((r) => r.url.startsWith(`/api/hosts/${A}/`)));
    f.answerDownload();
    await Promise.resolve();
  } finally { f.close(); }
});

await check('missing-host-rejected', async () => {
  const f = await fixture('missing-host', 'path-menu.js');
  try {
    await assert.rejects(f.downloadToMac({ ws: 'synthetic-shared-ws', path: '/synthetic/report.txt' }), /hostID/);
    assert.equal(f.messages.length, 0, '缺少来源 host 时不能回退到当前 host');
  } finally { f.close(); }
});

console.log(JSON.stringify({ results, sources }, null, 2));
