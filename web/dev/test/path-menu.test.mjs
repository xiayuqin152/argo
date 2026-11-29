// Terminal file-path menu and code peek rules (FT3-02, FT31-02).
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { relativePath, peekWindow, dirZipURL, dirConfirmText, skippedText } from '../../js/path-menu-model.js';
import { activeHostID, clientFor, setActiveHost, setHostDirectory, setPageHost } from '../../js/host-client.js';
import { fileURL } from '../../js/images-model.js';

test('the relative path is taken from the deepest workspace root', () => {
  const roots = ['/w/repo', '/w/repo/sub', '/w/other/'];
  assert.equal(relativePath('/w/repo/sub/a [1]*.go', roots), 'a [1]*.go');
  assert.equal(relativePath('/w/repo/x/y.go', roots), 'x/y.go');
  assert.equal(relativePath('/w/other/z', roots), 'z');
  assert.equal(relativePath('/w/repository/z', roots), null, 'a sibling with the same prefix is not inside');
  assert.equal(relativePath('/w/repo', roots), null);
  assert.equal(relativePath('/tmp/x', roots), null);
});

test('a peek shows five lines on each side, clipped at the file edges', () => {
  const lines = Array.from({ length: 20 }, (_, i) => `L${i + 1}`);
  assert.deepEqual(peekWindow(lines, 10, true), { from: 5, to: 15, lines: lines.slice(4, 15) });
  assert.deepEqual(peekWindow(lines, 2, true).from, 1);
  assert.deepEqual(peekWindow(lines, 19, true).to, 20);
  assert.match(peekWindow(lines, 21, true).problem, /只有 20 行/);
  assert.match(peekWindow(lines, 21, false).problem, /1 MiB 之外/);
});

test('a directory zip carries the confirmed numbers and names what was skipped', () => {
  const plan = { name: 'perf [1]*?.zip', files: 2400, bytes: 300 << 20, skipped: 2 };
  const u = new URL(dirZipURL({ ws: 'w1', path: '/tmp/perf [1]*?', terminal: 't1' }, plan), 'http://x');
  assert.equal(u.pathname, '/api/download/dir');
  assert.deepEqual(Object.fromEntries(u.searchParams), { ws: 'w1', path: '/tmp/perf [1]*?', files: '2400', bytes: String(300 << 20), terminal: 't1' });
  assert.equal(new URL(dirZipURL({ ws: 'w1', path: '/w/a' }, plan), 'http://x').searchParams.has('terminal'), false);
  assert.equal(dirConfirmText(plan), '「perf [1]*?.zip」会有 2400 个文件，共 300 MB，打包和传输都会比较久。');
  assert.equal(skippedText(0), '');
  assert.equal(skippedText(undefined), '', 'an old shell replies without skipped');
  assert.match(skippedText(3), /^；跳过 3 项（/);
});

test('browser file and zip downloads stay on the file host through a host switch', async (t) => {
  setPageHost('self');
  setHostDirectory([{ id: 'remote-A', kind: 'remote' }, { id: 'remote-B', kind: 'remote' }]);
  setActiveHost('remote-B');
  t.after(() => { setPageHost('self'); setActiveHost('self'); });
  const requests = [], saved = [], faults = [], plans = [];
  t.mock.method(globalThis, 'fetch', async (url, init) => {
    requests.push({ url, init });
    return new Response('download bytes');
  });
  const source = fs.readFileSync(new URL('../../js/path-menu.js', import.meta.url), 'utf8')
    .replace(/^import .*;\n/gm, '').replace(/^export /gm, '');
  const sandbox = {
    clientFor, fileURL, dirZipURL, skippedText,
    fetch: (...args) => globalThis.fetch(...args),
    apiFor: (hostID) => ({ dirPlan: async (file) => {
      plans.push({ hostID, file });
      setActiveHost('self');
      return { name: 'report.zip', files: 2, bytes: 14, skipped: 0 };
    } }),
    inNativeShell: () => false, basename: (p) => p.split('/').at(-1),
    h: (_tag, attrs) => ({ click() { saved.push(attrs.download); }, remove() {} }),
    document: { body: { append() {} }, addEventListener() {} },
    window: { addEventListener() {} }, bus: { on() {} },
    URL: { createObjectURL: () => 'blob:private-download', revokeObjectURL() {} },
    toast() {}, toastError: (...args) => faults.push(args), setTimeout: (fn) => fn(),
  };
  sandbox.api = { dirPlan: (file) => sandbox.apiFor(activeHostID()).dirPlan(file) };
  vm.runInNewContext(source + '\nthis.downloadFile = downloadFile; this.downloadDir = downloadDir;', sandbox);
  const file = { hostID: 'remote-A', ws: 'same-ws', path: '/same/report.txt' };
  await sandbox.downloadFile(file);
  await sandbox.downloadDir({ ...file, path: '/same' });
  assert.deepEqual(faults, []);
  assert.deepEqual(saved, ['report.txt', 'report.zip']);
  assert.equal(plans[0].hostID, 'remote-A', 'planning uses the resource host');
  assert.deepEqual(requests.map(({ url }) => new URL(url, 'http://local').pathname), [
    '/api/hosts/remote-A/download', '/api/hosts/remote-A/download/dir',
  ]);
  assert.ok(requests.every(({ init }) => init.credentials === 'same-origin'));
  const zip = new URL(requests[1].url, 'http://local');
  assert.equal(zip.searchParams.get('files'), '2');
  assert.equal(zip.searchParams.get('bytes'), '14');
});
