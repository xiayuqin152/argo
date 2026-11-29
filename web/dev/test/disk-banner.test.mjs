// FT47-02: a refused write raises one banner per mount, not a toast each.
import test from 'node:test';
import assert from 'node:assert/strict';
import { noteRefusal, bannerText, isDiskCode } from '../../js/disk-banner-model.js';
import { api, ApiError } from '../../js/api.js';
import { bus } from '../../js/util.js';

const full = (mount, free) => ({ error: `远程 ${mount} 磁盘已满（剩余 ${free}），这次没有写入`, code: 'disk_full', mount });

test('refusals on one mount fold into one banner with the latest summary', () => {
  const banners = new Map();
  const a = noteRefusal(banners, full('/srv/data', '120 MB'));
  const b = noteRefusal(banners, full('/srv/data', '80 MB'));
  const c = noteRefusal(banners, full('/tmp', '0 B'));
  const r = noteRefusal(banners, { error: '远程 /srv/data 磁盘是只读的，这次没有写入', code: 'disk_readonly', mount: '/srv/data' });
  assert.equal(a, b);
  assert.equal(new Set([a, c, r]).size, 3, 'another mount, or read-only on the same mount, is its own banner');
  assert.deepEqual(bannerText(banners.get(a)), { line: '远程 /srv/data 磁盘已满（剩余 80 MB），这次没有写入', detail: '2 次写入都没有生效，清理空间后再试' });
  assert.deepEqual(bannerText(banners.get(c)), { line: '远程 /tmp 磁盘已满（剩余 0 B），这次没有写入', detail: '刚才的写入没有生效，清理空间后再试' });
  assert.equal(bannerText(banners.get(r)).detail, '刚才的写入没有生效，确认磁盘恢复可写后再试');
  assert.ok(isDiskCode('disk_full') && isDiskCode('disk_readonly') && !isDiskCode('not_found') && !isDiskCode(undefined));
});

test('api.js raises the banner for a 507 disk body and still rejects the call', async (t) => {
  const real = globalThis.fetch;
  t.after(() => { globalThis.fetch = real; });
  const body = { ...full('/srv/data', '0 B'), detail: 'write /x: no space left on device', free: 0 };
  globalThis.fetch = async () => new Response(JSON.stringify(body), { status: 507, headers: { 'content-type': 'application/json' } });
  const seen = [];
  const off = bus.on('disk-refused', (b) => seen.push(b));
  t.after(() => off?.());
  const e = await api.createWorkspace({ name: 'x' }).catch((x) => x);
  assert.ok(e instanceof ApiError && e.status === 507 && e.code === 'disk_full');
  assert.deepEqual(seen, [body]);
  globalThis.fetch = async () => new Response(JSON.stringify({ error: '目标已存在', code: 'conflict' }), { status: 409 });
  await api.createWorkspace({ name: 'x' }).catch(() => {});
  assert.equal(seen.length, 1, 'other errors raise nothing');
});
