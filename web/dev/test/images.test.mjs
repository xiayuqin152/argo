import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { createDOM } from './support/overlay-dom.mjs';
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
test('plain and quoted image paths keep literal percent characters; only Markdown destinations URI-decode', () => {
  const literal = '/tmp/100%20中文.png', malformedEscape = '/tmp/100%ZZ.png';
  const actual = {
    tokens: [literal, malformedEscape].map((text) => imagePathTokens(text).map((t) => t.path)),
    plain: referencedFiles(literal, '/repo'),
    quoted: referencedFiles(`"${literal}"`, '/repo'),
    chatPlain: extractChatImagePaths(literal, '/repo').paths,
    chatQuoted: extractChatImagePaths(`请用 Read查看图片：@"${literal}"`, '/repo').paths,
    markdown: referencedFiles('![x](/tmp/100%20%E4%B8%AD%E6%96%87.png)', '/repo'),
    chatMarkdown: extractChatImagePaths('![x](/tmp/100%20%E4%B8%AD%E6%96%87.png)', '/repo').paths,
  };
  assert.deepEqual(actual, {
    tokens: [[literal], [malformedEscape]],
    plain: [literal],
    quoted: [literal],
    chatPlain: [literal],
    chatQuoted: [literal],
    markdown: ['/tmp/100 中文.png'],
    chatMarkdown: ['/tmp/100 中文.png'],
  });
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

async function loadImagesHarness({ nativeShell = true } = {}) {
  const dom = createDOM();
  dom.document.head = dom.document.createElement('head');
  dom.document.prepend(dom.document.head);
  const readJs = (name) => fs.readFileSync(new URL(`../../js/${name}`, import.meta.url), 'utf8');
  const imagesSrc = readJs('images.js');
  const utilSrc = readJs('util.js');
  let nowMs = 1_700_000_000_000;
  class FakeDate extends Date {
    static now() { return nowMs; }
  }
  const posts = [];
  const copied = [];
  const busEvents = [];
  const scrollCalls = [];
  const origScrollIntoView = dom.Node.prototype.scrollIntoView;
  dom.Node.prototype.scrollIntoView = function (arg) {
    scrollCalls.push({ node: this, arg });
    return origScrollIntoView.call(this, arg);
  };
  let activeModal = null;
  const openModals = [];
  const context = vm.createContext({
    console,
    Date: FakeDate,
    document: dom.document,
    Node: dom.Node,
    window: Object.assign(dom.window, { innerWidth: 1200, innerHeight: 900 }),
    navigator: {},
    setTimeout,
    clearTimeout,
  });
  const modules = new Map();
  async function load(specifier) {
    if (modules.has(specifier)) return modules.get(specifier);
    let mod;
    if (specifier === './images.js') mod = new vm.SourceTextModule(imagesSrc, { context, identifier: new URL('../../js/images.js', import.meta.url).pathname });
    else if (specifier === './util.js') mod = new vm.SourceTextModule(utilSrc, { context, identifier: new URL('../../js/util.js', import.meta.url).pathname });
    else if (specifier === './artifact-native.js') mod = new vm.SyntheticModule(['nativeArtifact'], function () {
      this.setExport('nativeArtifact', async (op, payload) => { copied.push({ op, payload }); });
    }, { context });
    else if (specifier === './state.js') mod = new vm.SyntheticModule(['app'], function () {
      this.setExport('app', { wsId: 'w1', ui: { ctx: 'c1' }, home: '/home/u', ws: null });
    }, { context });
    else if (specifier === './ui.js') mod = new vm.SyntheticModule(['modal', 'toastError'], function () {
      this.setExport('modal', (opts) => new Promise((resolve) => {
        const heading = dom.document.createElement('h2');
        heading.textContent = opts.title;
        const header = dom.document.createElement('header');
        header.append(heading);
        const bodyWrap = dom.document.createElement('div');
        bodyWrap.className = 'body';
        bodyWrap.append(opts.body);
        const box = dom.document.createElement('div');
        box.className = 'dialog';
        box.append(header, bodyWrap);
        dom.document.getElementById('overlays').append(box);
        const close = (v = null) => {
          box.remove();
          opts.onDispose?.(v);
          activeModal = null;
          resolve(v);
        };
        const ctl = { box, close };
        opts.init?.(ctl);
        activeModal = { opts, box, heading, close };
        openModals.push(activeModal);
      }));
      this.setExport('toastError', () => {});
    }, { context });
    else if (specifier === './bridge.js') mod = new vm.SyntheticModule(['post', 'inNativeShell'], function () {
      this.setExport('post', (msg) => posts.push(msg));
      this.setExport('inNativeShell', () => nativeShell);
    }, { context });
    else if (specifier === './images-model.js') mod = new vm.SyntheticModule(['isImage', 'previewKind', 'fileURL', 'inlineURL', 'referencedFiles', 'zoomTo'], function () {
      this.setExport('isImage', isImage);
      this.setExport('previewKind', previewKind);
      this.setExport('fileURL', (f, img = true, opts = {}) => {
        const q = `?ws=${encodeURIComponent(f.ws || '')}&path=${encodeURIComponent(f.path || '')}`;
        return (opts.leaf ? '/api/' : '/api/') + (img ? 'image' : 'artifact') + q;
      });
      this.setExport('inlineURL', inlineURL);
      this.setExport('referencedFiles', referencedFiles);
      this.setExport('zoomTo', zoomTo);
    }, { context });
    else if (specifier === './host-client.js') mod = new vm.SyntheticModule(['activeHostID', 'absoluteURL', 'clientFor'], function () {
      this.setExport('activeHostID', () => 'self');
      this.setExport('absoluteURL', (p) => 'http://127.0.0.1' + p);
      this.setExport('clientFor', () => ({ leafPath: (p) => p }));
    }, { context });
    else if (specifier === './page-key.js') mod = new vm.SyntheticModule(['mediaURL', 'mediaKey', 'pageKey', 'ensureMediaKey', 'retryImageWithMediaKey'], function () {
      this.setExport('mediaURL', (u) => u);
      this.setExport('mediaKey', () => '');
      this.setExport('pageKey', () => '');
      this.setExport('ensureMediaKey', async () => false);
      this.setExport('retryImageWithMediaKey', (img, _u, onFail) => img?.addEventListener?.('error', () => onFail?.(), { once: true }));
    }, { context });
    else if (specifier === './navigation.js') mod = new vm.SyntheticModule(['navigationIntent'], function () {
      this.setExport('navigationIntent', () => () => true);
    }, { context });
    else if (specifier === './contexts.js') mod = new vm.SyntheticModule(['agentContext'], function () {
      this.setExport('agentContext', () => 'c1');
    }, { context });
    else if (specifier === './data-preview.js') mod = new vm.SyntheticModule(['openDataPreview'], function () {
      this.setExport('openDataPreview', async () => {});
    }, { context });
    else {
      const escaped = specifier.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
      const all = [imagesSrc, utilSrc].join('\n');
      const names = [...new Set([...all.matchAll(new RegExp(`(?:import|export)\\s+\\{([^}]+)\\}\\s+from\\s+'${escaped}'`, 'g'))]
        .flatMap((m) => m[1].split(',').map((n) => n.trim().split(/\s+as\s+/)[0]).filter(Boolean)))];
      mod = new vm.SyntheticModule(names, function () { for (const n of names) this.setExport(n, () => ''); }, { context });
    }
    modules.set(specifier, mod);
    if (mod instanceof vm.SourceTextModule) await mod.link(load);
    return mod;
  }
  const mod = await load('./images.js');
  await mod.evaluate();
  const utilMod = modules.get('./util.js');
  utilMod.namespace.bus.on('open-path', (p) => busEvents.push({ type: 'open-path', payload: p }));
  utilMod.namespace.bus.on('code-image', (p) => busEvents.push({ type: 'code-image', payload: p }));
  return {
    dom,
    images: mod.namespace,
    posts,
    copied,
    busEvents,
    scrollCalls,
    get activeModal() { return activeModal; },
    openModals,
    advanceNow: (ms) => { nowMs += ms; },
  };
}

test('viewImage multi-image gallery: keyboard nav, clamping, title & counter, zoom reset, active copy/open/drag, filmstrip, wheel/swipe, and cleanup', async () => {
  const h = await loadImagesHarness({ nativeShell: true });
  const { document, dispatch } = h.dom;
  const keydownCount = () => (document.listeners.get('keydown') || []).length;
  const baseKeydowns = keydownCount();

  // 1. Single-image backwards compatibility omits counter, nav buttons, and filmstrip.
  const singleDone = h.images.viewImage({ url: '/api/image?path=%2Ftmp%2Fsolo.png', path: '/tmp/solo.png', name: 'solo.png', ctx: 'c1', terminal: 't1' });
  assert.ok(h.activeModal);
  assert.equal(h.activeModal.opts.center, true);
  assert.equal(h.activeModal.heading.textContent, 'solo.png');
  assert.equal(h.activeModal.box.querySelector('.image-counter'), null);
  assert.equal(h.activeModal.box.querySelector('.image-nav'), null);
  assert.equal(h.activeModal.box.querySelector('.image-filmstrip'), null);
  // Arrow keys do not preventDefault on single image; zoom keys still work.
  assert.equal(dispatch(document.body, 'keydown', { key: 'ArrowRight' }).defaultPrevented, false);
  const plusEv = dispatch(document.body, 'keydown', { key: '+' });
  assert.equal(plusEv.defaultPrevented, true);
  assert.equal(h.activeModal.box.querySelector('.image-tools output').textContent, '125%');
  dispatch(document.body, 'keydown', { key: '0' });
  assert.equal(h.activeModal.box.querySelector('.image-tools output').textContent, '100%');
  h.activeModal.close();
  await singleDone;
  assert.equal(keydownCount(), baseKeydowns, 'single-image close removes keydown listener');

  // 2. Multi-image gallery filters invalid items, maps index accurately, and supports full navigation.
  const gallery = [
    { url: 'https://evil.example/blocked.png', name: 'blocked.png' },
    { url: '/api/terminals/t1/chat/image?offset=10&path=%2Ftmp%2Ffirst.png', leafUrl: '/api/terminals/t1/chat/image?offset=10&path=%2Ftmp%2Ffirst.png', path: '/tmp/first.png', name: 'first.png', ctx: 'c1', terminal: 't1' },
    { url: '/api/terminals/t1/chat/image?offset=20&item=u1:0&index=0', leafUrl: '/api/terminals/t1/chat/image?offset=20&item=u1:0&index=0', name: 'inline-shot.png', ctx: 'c1', terminal: 't1' },
    { url: '/api/terminals/t1/chat/image?offset=30&path=%2Ftmp%2Flast.webp', leafUrl: '/api/terminals/t1/chat/image?offset=30&path=%2Ftmp%2Flast.webp', path: '/tmp/last.webp', name: 'last.webp', ctx: 'c1', terminal: 't1' },
  ];
  // Pass raw index 2 -> after skipping invalid item 0, maps to valid index 1 ('inline-shot.png').
  const multiDone = h.images.viewImage(gallery[2], { images: gallery, index: 2 });
  const m = h.activeModal;
  assert.ok(m);
  assert.equal(m.opts.center, true);
  const img = m.box.querySelector('.image-full');
  const viewport = m.box.querySelector('.image-viewport');
  const counter = m.box.querySelector('.image-counter');
  const zoomOut = m.box.querySelector('.image-tools output');
  const prevBtn = m.box.querySelector('.image-nav-prev');
  const nextBtn = m.box.querySelector('.image-nav-next');
  const filmButtons = m.box.querySelectorAll('.image-filmstrip-item');
  const openCodeBtn = [...m.box.querySelectorAll('.image-tools button')].find((b) => b.textContent === '在 VS Code 打开');
  const copyBtn = [...m.box.querySelectorAll('.image-tools button')].find((b) => b.textContent === '复制图片');

  assert.equal(m.heading.textContent, 'inline-shot.png');
  assert.equal(counter.textContent, '2 / 3');
  assert.equal(img.getAttribute('src'), gallery[2].url);
  assert.equal(prevBtn.disabled, false);
  assert.equal(nextBtn.disabled, false);
  assert.equal(filmButtons.length, 3);
  assert.equal(filmButtons[1].getAttribute('aria-current'), 'true');
  // Active item 1 has no path and no loaded canvas yet -> 在 VS Code 打开 disabled until load (and re-disabled on error).
  assert.equal(openCodeBtn.disabled, true);
  dispatch(img, 'error');
  assert.equal(openCodeBtn.disabled, true);
  assert.match(m.box.querySelector('.error-text').textContent, /无法读取/);

  // Zoom in before sliding, then ArrowRight -> steps to index 2, resets zoom & error, updates title/counter/openCode.
  dispatch(document.body, 'keydown', { key: '=' });
  assert.equal(zoomOut.textContent, '125%');
  h.scrollCalls.length = 0;
  const rightEv = dispatch(document.body, 'keydown', { key: 'ArrowRight' });
  assert.equal(rightEv.defaultPrevented, true);
  assert.equal(m.heading.textContent, 'last.webp');
  assert.equal(counter.textContent, '3 / 3');
  assert.equal(img.getAttribute('src'), gallery[3].url);
  assert.equal(zoomOut.textContent, '100%', 'slide resets zoom to 100%');
  assert.equal(img.style.width, '');
  assert.equal(img.style.maxWidth, '100%');
  assert.equal(m.box.querySelector('.error-text').textContent, '', 'slide clears previous error text');
  assert.equal(nextBtn.disabled, true, 'next button disabled at last item');
  assert.equal(prevBtn.disabled, false);
  assert.equal(filmButtons[2].getAttribute('aria-current'), 'true');
  assert.equal(filmButtons[1].getAttribute('aria-current'), null);
  assert.equal(h.scrollCalls.at(-1)?.node, filmButtons[2], 'goTo scrolls active filmstrip thumb into view');
  assert.equal(openCodeBtn.disabled, false, 'path-backed active item enables VS Code open');

  // Clamping past end stays at 3 / 3.
  dispatch(document.body, 'keydown', { key: 'ArrowRight' });
  assert.equal(counter.textContent, '3 / 3');

  // Active copy, open-path, and dragstart reflect CURRENT item (index 2: last.webp), not initial slide!
  copyBtn.click();
  await Promise.resolve();
  assert.equal(h.copied.at(-1).op, 'copy');
  assert.equal(h.copied.at(-1).payload.url, gallery[3].leafUrl);
  openCodeBtn.click();
  assert.deepEqual(JSON.parse(JSON.stringify(h.busEvents.at(-1))), { type: 'open-path', payload: { ctx: 'c1', path: '/tmp/last.webp', terminal: 't1' } });
  dispatch(img, 'dragstart');
  assert.equal(h.posts.at(-1).op, 'drag');
  assert.equal(h.posts.at(-1).url, gallery[3].leafUrl);
  assert.equal(h.posts.at(-1).name, 'last.webp');

  // Modifier keys on ArrowLeft do NOT slide.
  const metaLeft = dispatch(document.body, 'keydown', { key: 'ArrowLeft', metaKey: true });
  assert.equal(metaLeft.defaultPrevented, false);
  assert.equal(counter.textContent, '3 / 3');

  // Home jumps to index 0 (first.png), End jumps to index 2 (last.webp), filmstrip click jumps to index 1.
  dispatch(document.body, 'keydown', { key: 'Home' });
  assert.equal(counter.textContent, '1 / 3');
  assert.equal(m.heading.textContent, 'first.png');
  assert.equal(prevBtn.disabled, true);
  dispatch(document.body, 'keydown', { key: 'ArrowLeft' });
  assert.equal(counter.textContent, '1 / 3', 'clamped at start');
  openCodeBtn.click();
  assert.equal(h.busEvents.at(-1).payload.path, '/tmp/first.png');

  dispatch(document.body, 'keydown', { key: 'End' });
  assert.equal(counter.textContent, '3 / 3');
  filmButtons[1].click();
  assert.equal(counter.textContent, '2 / 3');
  assert.equal(m.heading.textContent, 'inline-shot.png');
  // Once raster image loads on a path-less item, 在 VS Code 打开 enables.
  assert.equal(openCodeBtn.disabled, true);
  img.naturalWidth = 100;
  img.naturalHeight = 80;
  dispatch(img, 'load');
  assert.equal(openCodeBtn.disabled, false, 'loaded raster canvas enables VS Code open');

  // Trackpad horizontal wheel steps once and enforces 280ms cooldown.
  const w1 = dispatch(viewport, 'wheel', { deltaX: 40, deltaY: 2 });
  assert.equal(w1.defaultPrevented, true);
  assert.equal(counter.textContent, '3 / 3');
  // Immediate second flick within 280ms is suppressed (prevented, no step).
  const w2 = dispatch(viewport, 'wheel', { deltaX: -40, deltaY: 2 });
  assert.equal(w2.defaultPrevented, true);
  assert.equal(counter.textContent, '3 / 3', 'cooldown suppresses rapid second wheel step');
  h.advanceNow(300);
  dispatch(viewport, 'wheel', { deltaX: -40, deltaY: 2 });
  assert.equal(counter.textContent, '2 / 3', 'wheel steps again after 280ms cooldown');
  // Wheel swipe does NOT step while zoomed in (zoom !== 1).
  dispatch(document.body, 'keydown', { key: '+' });
  h.advanceNow(300);
  dispatch(viewport, 'wheel', { deltaX: -40, deltaY: 2 });
  assert.equal(counter.textContent, '2 / 3', 'zoomed viewport does not hijack horizontal pan');
  dispatch(document.body, 'keydown', { key: '0' });

  // Touch swipe steps; mouse drag does not trigger touch swipe.
  dispatch(viewport, 'pointerdown', { pointerType: 'mouse', pointerId: 1, clientX: 200, clientY: 100 });
  dispatch(viewport, 'pointerup', { pointerType: 'mouse', pointerId: 1, clientX: 100, clientY: 100 });
  assert.equal(counter.textContent, '2 / 3', 'mouse drag ignored by swipe handler');
  dispatch(viewport, 'pointerdown', { pointerType: 'touch', pointerId: 2, clientX: 200, clientY: 100 });
  dispatch(viewport, 'pointerup', { pointerType: 'touch', pointerId: 2, clientX: 280, clientY: 110 });
  assert.equal(counter.textContent, '1 / 3', 'touch swipe right goes to previous image');

  // Closing modal removes keydown listener completely.
  m.close();
  await multiDone;
  assert.equal(keydownCount(), baseKeydowns, 'all keydown listeners cleaned up on modal close');
  assert.equal(dispatch(document.body, 'keydown', { key: 'ArrowRight' }).defaultPrevented, false);

  // 2b. Shorthand file.images + file.index works and clamps out-of-range index.
  const shorthandDone = h.images.viewImage({
    images: [
      { url: '/api/image?path=%2Ftmp%2Fx.png', path: '/tmp/x.png', name: 'x.png' },
      { url: '/api/image?path=%2Ftmp%2Fy.png', path: '/tmp/y.png', name: 'y.png' },
    ],
    index: 99,
  });
  assert.equal(h.activeModal.heading.textContent, 'y.png');
  assert.equal(h.activeModal.box.querySelector('.image-counter').textContent, '2 / 2');
  h.activeModal.close();
  await shorthandDone;
  assert.equal(keydownCount(), baseKeydowns);

  // 3. messageImages wires gallery { images, index } and strip arrow-key focus navigation.
  const strip = h.images.messageImages('/repo/a.png /repo/b.png', [{ type: 'image/png', data: 'YWJj' }], { ws: 'w1', cwd: '/repo', ctx: 'c1', terminal: 't1' });
  document.body.append(strip);
  const thumbs = strip.querySelectorAll('button.image-thumb');
  assert.equal(thumbs.length, 3);
  thumbs[0].focus();
  assert.equal(document.activeElement, thumbs[0]);
  const stripRight = dispatch(thumbs[0], 'keydown', { key: 'ArrowRight' });
  assert.equal(stripRight.defaultPrevented, true);
  assert.equal(document.activeElement, thumbs[1], 'ArrowRight moves focus to next message-images thumb');
  dispatch(thumbs[1], 'keydown', { key: 'ArrowLeft' });
  assert.equal(document.activeElement, thumbs[0], 'ArrowLeft moves focus back to previous message-images thumb');

  thumbs[1].click();
  assert.ok(h.activeModal);
  assert.equal(h.activeModal.box.querySelector('.image-counter').textContent, '2 / 3');
  assert.equal(h.activeModal.heading.textContent, 'b.png');
  dispatch(document.body, 'keydown', { key: 'ArrowRight' });
  assert.equal(h.activeModal.box.querySelector('.image-counter').textContent, '3 / 3');
  h.activeModal.close();
  strip.remove();
});
