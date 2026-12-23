import test from 'node:test';
import assert from 'node:assert/strict';
import { reviewMessage, setMrParser } from '../../js/review-format.js';
globalThis.window ??= { addEventListener() {} };
globalThis.document ??= { addEventListener() {}, visibilityState: 'visible' };
globalThis.localStorage ??= { getItem: () => null, setItem() {}, removeItem() {} };
const { createApi } = await import('../../js/api.js');

function fixture() {
  const requests = [];
  const api = createApi({ hostID: 'review-test', async fetch(path, init) {
    const url = new URL(path, 'http://localhost');
    requests.push({ path: url.pathname, params: Object.fromEntries(url.searchParams),
      method: init.method, body: init.body && JSON.parse(init.body) });
    return Response.json({});
  } });
  return { api, requests };
}
const ws = 'workspace ?&', repo = '/project/git @ #/仓库', path = 'x + %/源文件.go';

test('native review and patch reads preserve reserved characters and stay on their selected host', async () => {
  const { api, requests } = fixture();
  const params = { ws, repo, kind: 'refs', base: 'a9c0b72^', head: 'a9c0b72' };
  await api.reviewFiles(params);
  await api.reviewPatch({ ...params, path, status: 'M' });
  await api.reviewViewed({ ws, repo, ref: params.head });
  await api.reviewNotes({ ws, repo, path });
  assert.deepEqual(requests.map(r => [r.path, r.params]), [
    ['/api/review/files', params],
    ['/api/review/patch', { ...params, path, status: 'M' }],
    ['/api/review/viewed', { ws, repo, ref: params.head }],
    ['/api/review/notes', { ws, repo, path }],
  ]);
  assert.ok(requests.every(r => r.method === 'GET'));
});

test('native note and viewed writes carry explicit workspace identity and exact anchors', async () => {
  const { api, requests } = fixture();
  const anchor = { ws, repo, path, ref: 'a9c0b72', side: 'old', body: '请检查', startLine: 12, endLine: 13 };
  await api.addReviewNote(anchor);
  await api.replyReviewNote('n:1', { ws, body: '已检查' });
  await api.updateReviewNote('n:1', { ws, resolved: true });
  await api.setReviewViewed({ ws, repo, path, ref: '', viewed: true });
  await api.reviewNote(ws, 'n:1');
  await api.deleteReviewNote(ws, 'n:1');
  assert.deepEqual(requests.map(r => [r.method, r.path, r.body || r.params]), [
    ['POST', '/api/review/notes', anchor],
    ['POST', '/api/review/notes/n%3A1/reply', { ws, body: '已检查' }],
    ['PUT', '/api/review/notes/n%3A1', { ws, resolved: true }],
    ['POST', '/api/review/viewed', { ws, repo, path, ref: '', viewed: true }],
    ['GET', '/api/review/notes/n%3A1', { ws }],
    ['DELETE', '/api/review/notes/n%3A1', { ws }],
  ]);
});

test('MR opening only fetches the remote branch when explicitly requested', async () => {
  setMrParser(raw => raw === 'owner/project!25' ? { mr: raw } : { error: 'invalid MR' });
  try {
    const { api, requests } = fixture();
    const review = reviewMessage({ context: 'task:work', mode: 'mr', repo, mr: 'owner/project!25' });
    const body = { ws, repo: review.repo, mr: review.mr };
    await api.reviewMrOpen({ ...body, fetch: false });
    await api.reviewMrOpen({ ...body, fetch: true });
    assert.deepEqual(requests.map(r => [r.path, r.body]), [
      ['/api/review/mr/open', { ...body, fetch: false }], ['/api/review/mr/open', { ...body, fetch: true }],
    ]);
    assert.throws(() => reviewMessage({ context: 'task:work', mode: 'mr', mr: 'bad' }), /invalid MR/);
  } finally { setMrParser(null); }
});
