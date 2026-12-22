// Report export state with controlled HTTP responses and the shared offline DOM.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { createDOM } from './support/overlay-dom.mjs';

const tick = () => new Promise(setImmediate);
const deferred = () => {
  let resolve, reject;
  const promise = new Promise((yes, no) => { resolve = yes; reject = no; });
  return { promise, resolve, reject };
};
const report = (day, markdown = `# 回顾 ${day} 📊\n`) => ({
  from: `${day}T00:00:00+08:00`, to: `${day}T23:00:00+08:00`,
  timezone: 'Asia/Shanghai', markdown, workspaces: [], merged: [], todos: [],
});

async function fixture() {
  const dom = createDOM(), requests = [], downloads = [], copied = [], blobs = new Map(), revoked = [];
  let dialog;
  const context = vm.createContext({ ...dom, console, Blob, URL: {
    createObjectURL(blob) { const url = `blob:report-${blobs.size}`; blobs.set(url, blob); return url; },
    revokeObjectURL(url) { revoked.push(url); },
  }, navigator: { platform: 'Linux', clipboard: { writeText: async text => copied.push(text) } },
  localStorage: dom.storage, setTimeout(fn) { fn(); return 0; }, clearTimeout() {} });
  const noop = () => {};
  const api = {
    timezone: async () => ({ timezone: 'Asia/Shanghai' }),
    digest(from, to) { const pending = deferred(); requests.push({ from, to, ...pending }); return pending.promise; },
  };
  const stubs = {
    'api.js': { api, apiFor: host => { assert.equal(host, 'source-host'); return api; } },
    'host-client.js': { activeHostID: () => 'source-host' },
    'host-storage.js': { storageSlot: (prefix, hostID) => `${prefix}.${hostID}` },
    'caps.js': { hasCap: () => false, CAP: {} },
    'commands.js': { register: noop },
    'ui.js': { modal(options) { dialog = options; dom.document.body.append(options.body); options.init?.({ box: options.body, close: noop }); },
      toast: noop, toastError: noop, promptDialog: noop },
    'error-detail.js': { showError: (el, err, prefix) => { el.textContent = prefix + err.message; } },
    'state.js': { app: { workspaces: [] } },
    'sidebar-model.js': { taggedName: row => row.title || '' },
    'agent-answer.js': { answerable: () => false, openAnswer: noop },
    'clis.js': { cliIcon: () => null }, 'cli-brand-icons.js': { CLI_BRAND_PATHS: {} },
    'perf.js': { count: noop }, 'page-state.js': { hydratePageState: noop, mirrorWrite: noop },
  };
  const modules = new Map();
  function load(name) {
    if (modules.has(name)) return modules.get(name);
    const values = stubs[name];
    const module = values ? new vm.SyntheticModule(Object.keys(values), function () {
      for (const [key, value] of Object.entries(values)) this.setExport(key, value);
    }, { context, identifier: name }) : new vm.SourceTextModule(
      fs.readFileSync(new URL(`../../js/${name}`, import.meta.url), 'utf8'), { context, identifier: name });
    modules.set(name, module);
    return module;
  }
  const entry = load('digest.js');
  await entry.link(name => load(name.replace(/^\.\//, '')));
  await entry.evaluate();
  const originalClick = dom.Node.prototype.click;
  dom.Node.prototype.click = function () {
    if (this.tagName === 'A') downloads.push({ name: this.getAttribute('download'), blob: blobs.get(this.getAttribute('href')) });
    else originalClick.call(this);
  };
  entry.namespace.openDigest();
  await tick();
  const button = label => [...dialog.body.querySelectorAll('button')].find(el => el.textContent === label);
  return { requests, downloads, copied, revoked, body: dialog.body,
    copy: button('复制为 Markdown'), download: button('下载 .md'),
    pick: label => button(label).click(),
  };
}

test('switching report ranges cannot export the previous report while loading or after failure', async () => {
  const f = await fixture();
  f.requests[0].resolve(report('2026-11-17'));
  await tick();
  f.download.click();
  assert.equal(await f.downloads[0].blob.text(), report('2026-11-17').markdown);
  f.pick('昨天');
  f.copy.click(); f.download.click();
  await tick();
  assert.equal(f.downloads.length, 1, 'loading 昨天 must not download 今天');
  assert.equal(f.copied.length, 0, 'copy uses the same current report');
  assert.equal(f.download.disabled, true);
  assert.equal(f.copy.disabled, true);
  f.requests[1].reject(Error('synthetic report unavailable'));
  await tick();
  f.copy.click(); f.download.click();
  assert.equal(f.downloads.length, 1, 'a failed range must not retain the old export');
  assert.match(f.body.querySelector('.dg-status').textContent, /synthetic report unavailable/);
  [...f.body.querySelectorAll('button')].find(el => el.textContent === '重试').click();
  await tick();
  f.requests[2].resolve(report('2026-11-16'));
  await tick();
  f.copy.click(); f.download.click();
  await tick();
  assert.equal(f.download.disabled, false);
  assert.deepEqual(f.copied, [report('2026-11-16').markdown]);
  assert.equal(f.downloads[1].name, 'argo-digest-2026-11-16.md');
  assert.equal(await f.downloads[1].blob.text(), report('2026-11-16').markdown);
});

test('only the newest range response enables export, including empty and bounded multi-page reports', async () => {
  const f = await fixture();
  assert.equal(f.download.disabled, true, 'initial loading has no export');
  f.pick('昨天');
  await tick();
  const markdown = '# 中文报告 📊\n' + '正常内容 🧪\n'.repeat(40000) + 'REPORT_END\n';
  f.requests[1].resolve(report('2026-11-16', markdown));
  await tick();
  f.requests[0].resolve(report('2026-11-17', 'STALE_REPORT'));
  await tick();
  f.download.click();
  assert.equal(f.downloads.length, 1);
  assert.equal(f.downloads[0].name, 'argo-digest-2026-11-16.md');
  assert.equal(await f.downloads[0].blob.text(), markdown);
  assert.equal(f.downloads[0].blob.type, 'text/markdown;charset=utf-8');
  assert.equal(f.revoked.length, 1);
  f.pick('今天');
  await tick();
  f.requests[2].resolve(report('2026-11-17', ''));
  await tick();
  assert.equal(f.download.disabled, true);
  assert.equal(f.copy.disabled, true);
  f.download.click();
  assert.equal(f.downloads.length, 1);
  f.pick('最近 7 天');
  await tick();
  f.requests[3].resolve(report('2026-11-11', '# 没有数据\n'));
  await tick();
  f.download.click();
  assert.equal(await f.downloads[1].blob.text(), '# 没有数据\n', 'an empty-data report with Markdown remains downloadable');
});
