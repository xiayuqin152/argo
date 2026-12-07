// Production terminal-composer paste/upload callbacks with controlled DOM and
// transport. No browser, native clipboard or service is accessed.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import * as M from '../../js/delivery-model.js';
import { pastedImages, tooManyImagesText, unsupportedImagesText } from '../../js/clip-model.js';
import { errorParts, copyText } from '../../js/error-model.js';
import { ApiError, HostScopedMap } from '../../js/host-client.js';
import { createDOM } from './support/overlay-dom.mjs';

const source = fs.readFileSync(new URL('../../js/delivery.js', import.meta.url), 'utf8');
const section = (start, end) => {
  const a = source.indexOf(start), b = source.indexOf(end, a + start.length);
  assert.ok(a >= 0 && b > a, `production section ${start}`);
  return source.slice(a, b);
};
const owners = section('const imageOwners = new HostScopedMap();', 'const imagesOf =');
const uploadImages = section('async function uploadImages(', '\nfunction renderImages(');
const paste = section('  const addImages = ', '  // FT59-04:');
const turn = () => new Promise(setImmediate);
const image = (name, type = 'image/png') => new File(['fixture bytes'], name, { type });
const util = fs.readFileSync(new URL('../../js/util.js', import.meta.url), 'utf8');
const h = util.slice(util.indexOf('export function h('), util.indexOf('// put(el,')).replace('export ', '');
const listenSource = util.slice(util.indexOf('function listen('), util.indexOf('const OPAQUE'));
const errorViews = fs.readFileSync(new URL('../../js/error-detail.js', import.meta.url), 'utf8')
  .replace(/^import .*;\n/gm, '').replace(/^export \{.*\};\n/gm, '').replace(/\bexport /g, '');

function composer() {
  const chips = [], uploads = [], warnings = [], copied = [], events = new Map();
  const id = 'original-agent', hostID = 'original-host';
  const composers = new HostScopedMap(() => hostID);
  const { document, Node } = createDOM();
  const notice = document.createElement('div');
  composers.bound(hostID).set(id, { notice });
  const ta = {
    value: 'draft ', addEventListener: (name, fn) => events.set(name, fn),
    setRangeText(text) { this.value += text; },
  };
  const context = {
    ta, notice, id, hostID, composers, HostScopedMap, M, pastedImages, tooManyImagesText, unsupportedImagesText,
    document, Node, errorParts, copyText,
    navigator: { clipboard: { writeText: async text => { copied.push(text); } } },
    setTimeout: () => 0, clearTimeout() {},
    hostApi: { pasteImage: async file => { uploads.push(file.name); return { path: `/uploads/${file.name}` }; } },
    apiFor: host => { assert.equal(host, hostID); return context.hostApi; },
    imagesOf: (terminal, host) => { assert.equal(terminal, id); assert.equal(host, hostID); return chips; },
    saveImages: (terminal, next, host) => { assert.equal(terminal, id); assert.equal(host, hostID); chips.splice(0, chips.length, ...next); },
    imageChip: async (file, path) => ({ name: file.name, path }),
    toast: message => warnings.push(message), grow() {}, afterEdit() {}, resumeTyped() {},
    richPaste: () => false, cleanPaste() {},
  };
  vm.runInNewContext(h + '\n' + listenSource + '\n' + errorViews + '\n' + owners + '\n' + uploadImages
    + '\nconst owner = imageOwner(id, hostID);\n' + paste, context);
  return { chips, uploads, warnings, copied, notice, ta, context,
    paste(files, text = '') {
      let prevented = false;
      events.get('paste')({ clipboardData: { files, getData: () => text }, preventDefault() { prevented = true; } });
      return prevented;
    },
  };
}

test('clipboard feedback: terminal composer retains text/chip order and the skipped-format notice', async () => {
  const c = composer();
  assert.equal(c.paste([image('first.png'), image('lost.tiff', 'image/tiff'), image('last.png')], 'keep text'), true);
  await turn();
  assert.deepEqual(c.uploads, ['first.png', 'last.png']);
  assert.deepEqual(c.chips.map(it => it.name), ['first.png', 'last.png']);
  assert.equal(c.ta.value, 'draft keep text');
  assert.match(c.notice.textContent, /1.*不支持|不支持.*1/);
  assert.equal(c.notice.dataset.kind, 'warn');
});

test('clipboard feedback: terminal composer keeps upload errors alongside skipped formats', async () => {
  const c = composer();
  c.context.hostApi.pasteImage = async () => { throw Error('fixture upload refused'); };
  c.paste([image('first.png'), image('lost.tiff', 'image/tiff')], 'keep text');
  await turn();
  assert.equal(c.ta.value, 'draft keep text');
  assert.equal(c.chips.length, 0);
  assert.match(c.notice.textContent, /fixture upload refused/);
  assert.match(c.notice.textContent, /1.*不支持|不支持.*1/);
  assert.equal(c.notice.dataset.kind, 'err');
});

test('clipboard feedback: terminal composer leaves ordinary text and image text alternatives alone', async () => {
  for (const files of [[], [image('alternative.tiff', 'image/tiff')]]) {
    for (const text of files.length ? ['text alternative'] : ['', 'ordinary text']) {
      const c = composer();
      assert.equal(c.paste(files, text), false);
      await turn();
      assert.equal(c.uploads.length, 0);
      assert.equal(c.notice.textContent, '');
      assert.deepEqual(c.warnings, []);
    }
  }
});

test('clipboard feedback: a later successful upload does not clear an earlier failure in the same paste', async () => {
  const c = composer();
  c.context.hostApi.pasteImage = async file => {
    if (file.name === 'bad.png') throw Error('fixture first upload refused');
    return { path: `/uploads/${file.name}` };
  };
  c.paste([image('bad.png'), image('good.png')], 'keep text');
  await turn();
  assert.deepEqual(c.chips.map(it => it.name), ['good.png']);
  assert.equal(c.ta.value, 'draft keep text');
  assert.match(c.notice.textContent, /fixture first upload refused/);
  assert.equal(c.notice.dataset.kind, 'err');
});

test('clipboard feedback: structured upload error retains details and copying beside a mixed-format warning', async t => {
  for (const partial of [false, true]) await t.test(partial ? 'partial success keeps prior and new chips' : 'reviewer PNG/TIFF counterexample', async () => {
    const c = composer();
    const detail = 'review storage failure\n' + 'diagnostic line\n'.repeat(40);
    const failure = new ApiError(500, '保存图片失败', { error: '保存图片失败', detail }, 'POST /api/paste-image');
    c.context.hostApi.pasteImage = async file => {
      if (file.name === 'bad.png') throw failure;
      return { path: `/uploads/${file.name}` };
    };
    if (partial) c.chips.push({ name: 'prior.png', path: '/uploads/prior.png' });
    const files = [image('bad.png'), image('skip.tiff', 'image/tiff')];
    if (partial) { files.unshift(image('first.png')); files.push(image('last.png')); }
    c.paste(files, 'keep text');
    await turn();
    assert.deepEqual(c.chips.map(it => it.name), partial ? ['prior.png', 'first.png', 'last.png'] : []);
    assert.equal(c.ta.value, 'draft keep text');
    assert.equal(c.notice.dataset.kind, 'err');
    assert.equal(c.notice.querySelectorAll('details').length, 1);
    assert.equal(c.notice.querySelectorAll('button.err-copy').length, 1);
    const details = c.notice.querySelector('details');
    assert.equal(details.getAttribute('open'), null, 'the raw diagnostic stays collapsed');
    assert.equal(details.querySelector('pre.err-raw').textContent, detail.trim());
    assert.equal(c.notice.querySelector('.err-summary').textContent, '图片上传失败：保存图片失败');
    assert.equal(c.notice.childNodes[1].textContent, '；' + unsupportedImagesText(1));
    assert.equal(c.notice.childNodes[1].nodeType, 3, 'the warning is a sibling text node');
    c.notice.querySelector('button.err-copy').click();
    await turn();
    assert.deepEqual(c.copied, [copyText('图片上传失败：保存图片失败', detail.trim())]);
  });
});
