// WN: 工作区详情的纯逻辑——列表标记文案、链接草稿校验（服务端会再校验一次）、
// 内部 MR 引用与「打开弹层只读一次」的每页缓存。
import test from 'node:test';
import assert from 'node:assert/strict';
import { LINK_KINDS, NOTE_MAX, TITLE_MAX, URL_MAX, linkKindLabel, normalizeDetails, hasDetails, detailsText, cleanLinkDraft, createLinkFactsCache } from '../../js/workspace-notes-model.js';

test('the list marker reads the server summary without inventing one', () => {
  assert.deepEqual(normalizeDetails(undefined), { notes: false, links: 0 });
  assert.deepEqual(normalizeDetails({ notes: true, links: 2 }), { notes: true, links: 2 });
  assert.deepEqual(normalizeDetails({ notes: 'yes', links: -1 }), { notes: false, links: 0 });
  assert.deepEqual(normalizeDetails({ notes: true, links: 1.5 }), { notes: true, links: 0 });
  assert.equal(hasDetails({}), false);
  assert.equal(hasDetails({ notes: true }), true);
  assert.equal(hasDetails({ links: 1 }), true);
  assert.equal(detailsText({ notes: true, links: 2 }), '有备注，2 个链接');
  assert.equal(detailsText({ notes: true }), '有备注');
  assert.equal(detailsText({ links: 1 }), '1 个链接');
  assert.equal(detailsText({}), '');
  assert.equal(linkKindLabel('mr'), 'MR');
  assert.equal(linkKindLabel('requirement'), '需求');
  assert.equal(linkKindLabel('doc'), '文档');
  assert.equal(linkKindLabel('other'), '链接');
});

test('a link draft is trimmed and checked like the server checks it', () => {
  const ok = cleanLinkDraft({ kind: 'mr', title: '  账单 MR  ', url: ' https://code.example.com/demo/svc-api/merge_requests/11 ' });
  assert.deepEqual(ok, { link: { kind: 'mr', title: '账单 MR', url: 'https://code.example.com/demo/svc-api/merge_requests/11' } });
  for (const kind of LINK_KINDS) assert.ok(cleanLinkDraft({ kind, title: 't', url: 'https://example.com/x' }).link, kind);

  const bad = [
    [{ kind: 'issue', title: 't', url: 'https://example.com' }, '链接类型'],
    [{ kind: 'doc', title: '   ', url: 'https://example.com' }, `1–${TITLE_MAX}`],
    [{ kind: 'doc', title: 'x'.repeat(TITLE_MAX + 1), url: 'https://example.com' }, `1–${TITLE_MAX}`],
    [{ kind: 'doc', title: 'a\u0007b', url: 'https://example.com' }, '控制字符'],
    [{ kind: 'doc', title: 't', url: '' }, 'http(s)'],
    [{ kind: 'doc', title: 't', url: 'not a link' }, 'http(s)'],
    [{ kind: 'doc', title: 't', url: 'ftp://example.com/x' }, 'http(s)'],
    [{ kind: 'doc', title: 't', url: 'javascript:alert(1)' }, 'http(s)'],
    [{ kind: 'doc', title: 't', url: 'https:///no-host' }, 'http(s)'],
    [{ kind: 'doc', title: 't', url: 'https://example.com/a b' }, 'http(s)'],
    [{ kind: 'doc', title: 't', url: 'https://example.com/' + 'x'.repeat(URL_MAX) }, 'http(s)'],
  ];
  for (const [draft, why] of bad) {
    const got = cleanLinkDraft(draft);
    assert.equal(got.link, undefined, JSON.stringify(draft));
    assert.ok(got.error.includes(why), `${JSON.stringify(draft)}: ${got.error}`);
  }
  // The note limit the textarea carries is the server's limit.
  assert.equal(NOTE_MAX, 20000);
});

test('opening the popover reads each MR link once per TTL, never in a loop', async () => {
  let now = 1000;
  const cache = createLinkFactsCache({ ttl: 30000, now: () => now });
  const calls = [];
  const load = async (url) => { calls.push(url); return { text: '!11' }; };
  const url = 'https://code.example.com/demo/svc-api/merge_requests/11';
  assert.deepEqual(await cache.get(url, load), { text: '!11' });
  assert.deepEqual(await cache.get(url, load), { text: '!11' });
  assert.equal(calls.length, 1, 'a second open inside the TTL reuses the value');
  now += 30000;
  await cache.get(url, load);
  assert.equal(calls.length, 2, 'the TTL expires');
  // Two links are two reads.
  await cache.get('https://code.example.com/demo/svc-api/merge_requests/12', load);
  assert.equal(calls.length, 3);
  // An empty URL never reads.
  let emptyReads = 0;
  assert.equal(await cache.get('', async () => { emptyReads++; return {}; }), null);
  assert.equal(emptyReads, 0);
  // Concurrent opens share one read.
  const slow = createLinkFactsCache({ ttl: 30000, now: () => 0 });
  let reads = 0;
  const pace = () => new Promise((r) => setTimeout(r, 5)).then(() => { reads++; return { text: '!11' }; });
  await Promise.all([slow.get(url, pace), slow.get(url, pace), slow.get(url, pace)]);
  assert.equal(reads, 1);
  // A failure is cached as null instead of retried; clear() forgets it.
  let failures = 0;
  const broken = 'https://code.example.com/demo/svc-api/merge_requests/99';
  assert.equal(await slow.get(broken, async () => { failures++; throw new Error('offline'); }), null);
  assert.equal(await slow.get(broken, async () => { failures++; throw new Error('offline'); }), null);
  assert.equal(failures, 1, 'a failed read is not retried inside the TTL');
  slow.clear();
  await slow.get(broken, async () => { failures++; return { text: '!99' }; });
  assert.equal(failures, 2, 'clear() forgets the cached failure');
});
