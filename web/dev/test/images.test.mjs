import test from 'node:test';
import assert from 'node:assert/strict';
import { isImage, imagePathTokens, previewKind, previewsPath, fileURL, referencedFiles, inlineURL, zoomTo } from '../../js/images-model.js';

test('terminal image tokens preserve quoted spaces, Unicode, locations and cell offsets', () => {
  const text = '图 /tmp/结果.png "out/with space.jpg" a.webp:3:4 https://x/y.png';
  const tokens = imagePathTokens(text);
  assert.deepEqual(tokens.map((t) => t.path), ['/tmp/结果.png', 'out/with space.jpg', 'a.webp']);
  for (const t of tokens) assert.equal(text.slice(t.start, t.end), t.text);
  assert.equal(tokens[2].line, 3); assert.equal(tokens[2].col, 4);
  assert.deepEqual(imagePathTokens('x.png.exe //host/x.png file:///tmp/a.jpg'), []);
});

test('artifact routing separates markdown, images, browser and Quick Look', () => {
  for (const p of ['a.png', 'A.JPEG', 'a.svg', 'a.gif', 'a.webp']) { assert.equal(isImage(p), true); assert.equal(previewKind(p), 'image'); }
  for (const [p, kind] of [['r.md', 'markdown'], ['r.markdown', 'markdown'], ['r.pdf', 'browser'], ['r.html', 'browser'], ['r.htm', 'browser'], ['r.docx', 'office'], ['r.ppt', 'office'], ['r.xlsx', 'office']]) assert.equal(previewKind(p), kind);
  for (const p of ['a.csv', 'a.TSV', 'x.log', 'ad.union.pack.log.2026110612', 'notes.txt', 'resp.json', 'results.jsonl', 'ev.NDJSON']) assert.equal(previewKind(p), 'data', p);
  for (const p of ['r.js', 'r.png.exe', 'r', 'a.mp4', 'x.log.gz', 'x.logs']) assert.equal(previewKind(p), null, p);
});
test('terminal path links preview every kind the viewer shows; Office and HTML only in the Mac client (FT3-01)', () => {
  for (const [p, web, mac] of [
    ['/r/report.html', false, true], ['/r/a [1]*?.htm', false, true], ['/r/notes.md', true, true], ['/r/p.pdf', true, true], ['/r/图.png', true, true],
    ['/r/out.csv', true, true], ['/r/app.log.1', true, true], ['/r/out.xlsx', false, true], ['/r/deck.pptx', false, true], ['/r/a*.docx', false, true], ['/r/main.go', false, false], ['/r/x.html.txt', true, true], ['/r/x.html.gz', false, false],
  ]) assert.deepEqual([previewsPath(p, false), previewsPath(p, true)], [web, mac], p);
});

test('image URLs retain workspace and terminal identity and encode paths as data', () => {
  const f = { ws: 'ws&x', path: '/tmp/图 a#?&.png', terminal: 't&1', hostID: 'self' };
  const url = new URL(fileURL(f), 'http://127.0.0.1:1234');
  assert.equal(url.pathname, '/api/image');
  assert.equal(url.searchParams.get('ws'), f.ws); assert.equal(url.searchParams.get('terminal'), f.terminal); assert.equal(url.searchParams.get('path'), f.path);
  assert.equal(new URL(fileURL(f, false), url).pathname, '/api/artifact');
  assert.throws(() => fileURL({ ...f, hostID: undefined }), { code: 'host_missing' }, 'a file without a host has no URL, not the local one');
});
test('image and artifact URLs follow the file\'s host: remote files go through the host route, never the local leaf', async () => {
  const { setHostDirectory, setActiveHost, SELF_HOST } = await import('../../js/host-client.js');
  const A = '00000000-0000-0000-0000-00000000000a';
  setHostDirectory([{ id: A, name: 'A', kind: 'remote', state: 'online', capabilities: [] }]);
  try {
    const f = { ws: 'w1', path: '/srv/a b.png', terminal: 't1' };
    assert.equal(new URL(fileURL({ ...f, hostID: A }), 'http://x.invalid').pathname, `/api/hosts/${A}/image`);
    assert.equal(new URL(fileURL({ ...f, hostID: A }, false), 'http://x.invalid').pathname, `/api/hosts/${A}/artifact`);
    assert.equal(new URL(fileURL({ ...f, hostID: A }), 'http://x.invalid').searchParams.get('path'), f.path, 'the query is the leaf query, unchanged');
    assert.throws(() => fileURL({ ...f, hostID: '00000000-0000-0000-0000-0000000000ff' }), { code: 'host_unknown' });
  } finally { setActiveHost(SELF_HOST); }
});
test('message references support markdown, quoted Unicode paths and cwd-relative paths', () => {
  assert.deepEqual(referencedFiles('![plot](./out/a.png) `/tmp/图 with spaces.svg` "charts/b.jpg" [paper](<docs/with spaces.pdf>) /tmp/plain.webp', '/repo', '/home/u'),
    ['/repo/out/a.png', '/tmp/图 with spaces.svg', '/repo/charts/b.jpg', '/repo/docs/with spaces.pdf', '/tmp/plain.webp']);
  assert.deepEqual(referencedFiles('out/a.png:12 and ./out/a.png /repo/out/a.png', '/repo'), ['/repo/out/a.png']);
  assert.deepEqual(referencedFiles('![a](~/a%20b.png)', '/repo', '/home/u'), ['/home/u/a b.png']);
});
test('message thumbnails never fetch remote or active URI schemes', () => {
  assert.deepEqual(referencedFiles('![a](https://example.org/a.png) `javascript:x.svg` data:image/png;base64,AAAA //host/a.png file:///tmp/a.png', '/repo'), []);
  assert.deepEqual(referencedFiles('![x](a%ZZ.png)', '/repo'), []);
  assert.deepEqual(referencedFiles('relative.png', ''), []);
});
test('inline thumbnails only accept bounded raster data URIs', () => {
  assert.equal(inlineURL({ type: 'image/png', data: 'YWJjZA==' }), 'data:image/png;base64,YWJjZA==');
  for (const image of [null, { type: 'image/svg+xml', data: 'AAAA' }, { type: 'text/html', data: 'AAAA' }, { type: 'image/png', data: '<script>' }, { type: 'image/png', data: 'a'.repeat(28 * 1024 * 1024 + 1) }]) assert.equal(inlineURL(image), null);
});
test('viewer zoom is bounded', () => { assert.equal(zoomTo(0.01), 0.1); assert.equal(zoomTo(100), 8); assert.equal(zoomTo(1.25), 1.25); });
