import test from 'node:test';
import assert from 'node:assert/strict';
import { isImage, imagePathTokens, previewKind, previewsPath, fileURL, referencedFiles, inlineURL, zoomTo, extractChatImagePaths, chatImageURL } from '../../js/images-model.js';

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

test('imagePathTokens strips leading @ on mentions without dropping internal @ or accepting blocked schemes', () => {
  const text = '请看 @/abs/path.png @"/path with space.png" @/tmp/icon@2x.png:3:4 @https://evil.test/a.png @file:///tmp/b.png @//host/c.png @data:image/png;base64,AAA @javascript:x.svg';
  const tokens = imagePathTokens(text);
  assert.deepEqual(tokens.map((t) => t.path), ['/abs/path.png', '/path with space.png', '/tmp/icon@2x.png']);
  for (const t of tokens) assert.equal(text.slice(t.start, t.end), t.text);
  assert.equal(tokens[2].line, 3);
  assert.equal(tokens[2].col, 4);
  assert.deepEqual(referencedFiles('请看 @/abs/path.png 和 @"/dir/a b.jpg"', '/repo'), ['/dir/a b.jpg', '/abs/path.png']);
});

test('extractChatImagePaths parses Argo attachment lines, Persona attached_images, and local/Markdown paths while stripping only extracted boilerplate', () => {
  const argoText = [
    '帮我看看这两张截图',
    '请用 Read查看图片：@/tmp/uploads/a.png',
    '请用图片查看工具查看图片：@"/tmp/uploads/my shot.jpg"',
  ].join('\n');
  assert.deepEqual(extractChatImagePaths(argoText), {
    paths: ['/tmp/uploads/a.png', '/tmp/uploads/my shot.jpg'],
    displayText: '帮我看看这两张截图',
  });

  const personaText = '<attached_images>\npath:/tmp/one.png\n/tmp/two.webp\n</attached_images>\n分析问题';
  assert.deepEqual(extractChatImagePaths(personaText), {
    paths: ['/tmp/one.png', '/tmp/two.webp'],
    displayText: '分析问题',
  });

  const imageOnly = '请用 Read查看图片：@/tmp/only.png';
  assert.deepEqual(extractChatImagePaths(imageOnly), {
    paths: ['/tmp/only.png'],
    displayText: '',
  });

  const mixed = '看 ![图](<./out/my plot.png>) 和 ![paren](/tmp/foo_(1).png) 和 [local](file:///tmp/a%20b.jpg) 以及 "charts/c.gif" 和 @/tmp/d.svg';
  const res = extractChatImagePaths(mixed, '/repo');
  assert.deepEqual(res.paths, ['/repo/out/my plot.png', '/tmp/foo_(1).png', '/tmp/a b.jpg', '/repo/charts/c.gif', '/tmp/d.svg']);
  assert.equal(res.displayText, mixed, 'prose containing inline paths stays untouched');
});

test('extractChatImagePaths rejects unsafe URI schemes, remote file:// hosts, and relative paths without cwd', () => {
  const unsafe = [
    '请用 Read查看图片：@https://example.com/a.png',
    '请用图片查看工具查看图片：@rel/local.png',
    '![web](http://example.com/b.png) ![data](data:image/png;base64,AAAA) ![js](javascript:alert(1).svg)',
    '![remote-file](file://evil.host/share/x.png) //host/y.png rel2.jpg',
  ].join('\n');
  const res = extractChatImagePaths(unsafe, '');
  assert.deepEqual(res.paths, []);
  assert.equal(res.displayText, unsafe, 'rejected boilerplate lines must not be stripped');

  const withCwd = extractChatImagePaths('请用图片查看工具查看图片：@rel/local.png\n说明文字', '/repo');
  assert.deepEqual(withCwd, { paths: ['/repo/rel/local.png'], displayText: '说明文字' });
});

test('extractChatImagePaths ignores inline code spans, fenced code blocks, and wildcard globs', () => {
  const proseWithCode = [
    '说明里提到 `@/path/paste-*.png` 和 `/tmp/in-backticks.png` 还有 `` `/tmp/double-backtick.jpg` ``',
    '```markdown',
    '请用 Read查看图片：@/tmp/inside-fence-explicit.png',
    '![fenced](/tmp/inside-fence.png)',
    '/tmp/plain-in-fence.webp',
    '```',
    '~~~',
    '/tmp/tilde-fence.png',
    '~~~',
    '通配符 /tmp/paste-*.png 和 /tmp/shot-?.png 以及 ![glob](/tmp/foo-*.jpg) 和 file:///tmp/bar%2A.png 都不应提取',
    '请用 Read查看图片：@/tmp/paste-*.png',
    '<attached_images>',
    '/tmp/bad-*.png',
    '</attached_images>',
  ].join('\n');
  const res = extractChatImagePaths(proseWithCode, '/repo');
  assert.deepEqual(res.paths, []);
  assert.equal(res.displayText, proseWithCode, 'code spans, fenced blocks and rejected wildcard lines remain untouched');

  const mixedValid = [
    '看看 `@/path/paste-*.png` 这个示例，真实截图如下：',
    '请用 Read查看图片：@/tmp/uploads/real-shot.png',
  ].join('\n');
  assert.deepEqual(extractChatImagePaths(mixedValid, '/repo'), {
    paths: ['/tmp/uploads/real-shot.png'],
    displayText: '看看 `@/path/paste-*.png` 这个示例，真实截图如下：',
  });
});

test('chatImageURL builds Mode A and Mode B URLs for local and remote hosts with leaf support', async () => {
  const { setHostDirectory, setActiveHost, SELF_HOST } = await import('../../js/host-client.js');
  const A = '00000000-0000-0000-0000-00000000000a';
  setHostDirectory([{ id: A, name: 'A', kind: 'remote', state: 'online', capabilities: [] }]);
  try {
    const modeA = new URL(chatImageURL({ hostID: 'self', terminal: 't/1', session: 's1', offset: 0, item: 'u1:0', index: 0 }), 'http://x.invalid');
    assert.equal(modeA.pathname, '/api/terminals/t%2F1/chat/image');
    assert.equal(modeA.searchParams.get('session'), 's1');
    assert.equal(modeA.searchParams.get('offset'), '0');
    assert.equal(modeA.searchParams.get('item'), 'u1:0');
    assert.equal(modeA.searchParams.get('index'), '0');
    assert.equal(modeA.searchParams.get('path'), null);

    const modeBRemote = new URL(chatImageURL({ hostID: A, terminal: 't2', session: 's2', offset: 4096, path: '/tmp/图 a.png' }), 'http://x.invalid');
    assert.equal(modeBRemote.pathname, `/api/hosts/${A}/terminals/t2/chat/image`);
    assert.equal(modeBRemote.searchParams.get('offset'), '4096');
    assert.equal(modeBRemote.searchParams.get('path'), '/tmp/图 a.png');

    const modeBLeaf = new URL(chatImageURL({ hostID: A, terminal: 't2', offset: 4096, path: '/tmp/图 a.png' }, { leaf: true }), 'http://x.invalid');
    assert.equal(modeBLeaf.pathname, '/api/terminals/t2/chat/image');
    assert.equal(modeBLeaf.searchParams.get('session'), null);

    assert.throws(() => chatImageURL({ hostID: 'self', terminal: 't1', offset: -1, path: '/tmp/a.png' }));
    assert.throws(() => chatImageURL({ hostID: 'self', terminal: 't1', offset: 0, item: 'u1:0', index: 0, path: '/tmp/a.png' }));
    assert.throws(() => chatImageURL({ hostID: undefined, terminal: 't1', offset: 0, path: '/tmp/a.png' }), { code: 'host_missing' });
  } finally { setActiveHost(SELF_HOST); }
});
