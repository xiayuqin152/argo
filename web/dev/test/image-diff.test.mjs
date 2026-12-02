// Image diff rules and the byte-identical copies carried by the two runtime
// packages (web/js for Argo's page, vscode-ext/loom-bridge for the webview).
// The viewer itself needs a DOM; web/dev/e2e-image-diff.mjs and the WebKit
// scenario drive it in real browsers.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const HERE = path.dirname(fileURLToPath(import.meta.url));
const REPO = path.resolve(HERE, '../../..');
const WEB = path.join(REPO, 'web');
const EXT = path.join(REPO, 'vscode-ext/loom-bridge');

const core = await import(path.join(WEB, 'js/image-diff-core.js'));
const coreExt = await import(path.join(EXT, 'image-diff-core.js'));
const view = await import(path.join(WEB, 'js/image-diff-view.js'));

const bytes = (p) => fs.readFileSync(p);

test('the shared viewer files are byte-identical in both runtime packages', () => {
  for (const [a, b] of [
    [path.join(WEB, 'js/image-diff-core.js'), path.join(EXT, 'image-diff-core.js')],
    [path.join(WEB, 'js/image-diff-view.js'), path.join(EXT, 'image-diff-view.js')],
    [path.join(WEB, 'css/image-diff.css'), path.join(EXT, 'image-diff.css')],
  ]) {
    assert.deepEqual(bytes(a), bytes(b), `${path.relative(REPO, a)} and ${path.relative(REPO, b)} drifted`);
  }
});

test('isImagePath and mimeFor accept the five formats and nothing else', () => {
  for (const [name, mime] of [['a.png', 'image/png'], ['b.JPG', 'image/jpeg'], ['c.jpeg', 'image/jpeg'], ['d.gif', 'image/gif'], ['e.webp', 'image/webp'], ['f.svg', 'image/svg+xml']]) {
    assert.equal(core.isImagePath(name), true, name);
    assert.equal(core.mimeFor(name), mime, name);
  }
  for (const name of ['a.txt', 'b.pngx', 'png', 'c.bmp', 'd.tiff', '']) {
    assert.equal(core.isImagePath(name), false, name);
    assert.equal(core.mimeFor(name), '', name);
  }
  assert.equal(core.isImagePath(null), false);
  assert.equal(core.mimeFor(undefined), '');
});

test('sniffMime reads magic bytes, not the extension', () => {
  const png = new Uint8Array([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0, 0]);
  assert.equal(core.sniffMime(png), 'image/png');
  assert.equal(core.sniffMime(Buffer.from([0xff, 0xd8, 0xff, 0xe0])), 'image/jpeg');
  assert.equal(core.sniffMime(new TextEncoder().encode('GIF89a....')), 'image/gif');
  const webp = new Uint8Array(16);
  webp.set(new TextEncoder().encode('RIFF'), 0);
  webp.set(new TextEncoder().encode('WEBP'), 8);
  assert.equal(core.sniffMime(webp), 'image/webp');
  assert.equal(core.sniffMime(new TextEncoder().encode('<?xml version="1.0"?>\n<svg xmlns="http://www.w3.org/2000/svg" width="1" height="1"><rect/></svg>')), 'image/svg+xml');
  assert.equal(core.sniffMime(new TextEncoder().encode('<html><body>no</body></html>')), '');
  assert.equal(core.sniffMime(new TextEncoder().encode('just text')), '');
  assert.equal(core.sniffMime(new Uint8Array(0)), '');
  assert.equal(core.sniffMime(null), '');
  // A .png holding HTML is not an image.
  assert.equal(core.sniffMime(new TextEncoder().encode('<svg-onload>')), '');
});

test('clampZoom keeps the viewer between 5% and 800%', () => {
  assert.equal(core.clampZoom(0), 1);
  assert.equal(core.clampZoom(-3), 0.05);
  assert.equal(core.clampZoom(0.001), 0.05);
  assert.equal(core.clampZoom(1.5), 1.5);
  assert.equal(core.clampZoom(99), 8);
  assert.equal(core.clampZoom('2'), 2);
  assert.equal(core.clampZoom(null), 1);
});

test('fitScale never enlarges a small image and halves the width side-by-side', () => {
  assert.equal(core.fitScale([{ width: 100, height: 100 }], { width: 400, height: 300 }, false), 1);
  assert.equal(core.fitScale([{ width: 800, height: 400 }], { width: 400, height: 300 }, false), 0.5);
  // Side-by-side halves the width only when both sides are there.
  assert.equal(core.fitScale([{ width: 800, height: 400 }], { width: 400, height: 300 }, true), 0.5);
  assert.equal(core.fitScale([{ width: 800, height: 400 }, { width: 800, height: 400 }], { width: 400, height: 300 }, true), 0.25);
  // The smaller of the two images decides the shared zoom.
  assert.equal(core.fitScale([{ width: 800, height: 400 }, { width: 1600, height: 800 }], { width: 400, height: 300 }, true), 0.125);
  assert.equal(core.fitScale([], { width: 400, height: 300 }, true), 1);
  assert.equal(core.fitScale([{ width: 100, height: 100 }], { width: 0, height: 0 }, true), 1);
  assert.equal(core.fitScale([{ width: 0, height: 0 }], { width: 400, height: 300 }, true), 1);
});

test('commonSize takes the largest side and bounds huge canvases', () => {
  assert.deepEqual(core.commonSize({ width: 100, height: 50 }, { width: 120, height: 40 }), { width: 120, height: 50, scale: 1 });
  assert.deepEqual(core.commonSize(null, { width: 10, height: 10 }), { width: 10, height: 10, scale: 1 });
  assert.deepEqual(core.commonSize(null, null), { width: 1, height: 1, scale: 1 });
  const big = core.commonSize({ width: 100000, height: 100000 }, { width: 1, height: 1 }, 4096, 16 * 1024 * 1024);
  assert.equal(big.scale < 1, true);
  assert.equal(big.width, 100000, 'natural size is kept; the caller scales with the same factor');
});

test('diffSize caps the pixel work and keeps the aspect ratio', () => {
  assert.deepEqual(core.diffSize(800, 400), { width: 800, height: 400, scaled: false });
  const big = core.diffSize(8000, 4000);
  assert.equal(big.scaled, true);
  assert.equal(big.width, 2048);
  assert.equal(big.height, 1024);
  const wide = core.diffSize(10000, 100);
  assert.equal(wide.width, 2048);
  assert.equal(wide.height, 20);
  assert.equal(core.diffSize(0, 0).width, 1);
});

test('diffRows marks changed pixels red and leaves unchanged pixels as quiet grey', () => {
  const a = new Uint8ClampedArray([
    255, 0, 0, 255, // changed in b
    0, 255, 0, 255, // same
    0, 0, 0, 0, // transparent black == transparent white after compositing
  ]);
  const b = new Uint8ClampedArray([
    0, 0, 255, 255,
    0, 255, 0, 255,
    255, 255, 255, 0,
  ]);
  const out = new Uint8ClampedArray(12);
  const changed = core.diffRows(a, b, out);
  assert.equal(changed, 1);
  assert.deepEqual([...out.slice(0, 4)], [255, 77, 109, 255], 'changed pixel is the red of the viewer');
  assert.deepEqual([...out.slice(4, 8)], [182, 182, 182, 80], 'unchanged pixel is the modified image greyed');
  assert.deepEqual([...out.slice(8, 12)], [255, 255, 255, 80], 'transparent RGB never counts as a change');
  assert.throws(() => core.diffRows(a, b, new Uint8ClampedArray(8)), /尺寸不一致/);
});

test('diffSummary reads as one status line', () => {
  assert.equal(core.diffSummary(0, 100).text, '没有像素差异');
  assert.equal(core.diffSummary(1, 100).text, '1 个像素不同（1.00%）');
  assert.equal(core.diffSummary(1, 200000).text, '1 个像素不同（<0.01%）');
  assert.equal(core.diffSummary(0, 0).percent, 0);
});

test('the viewer module exports the one entry both runtimes mount', () => {
  assert.equal(typeof view.createImageDiff, 'function');
  assert.equal(typeof coreExt.sniffMime, 'function');
});

test('diffRows matches reference compositing across all 256 alpha values, white parity, partial alpha, and buffer aliasing', () => {
  const refComposite = (data, i) => {
    const alpha = data[i + 3] / 255;
    return [
      Math.round(data[i] * alpha + 255 * (1 - alpha)),
      Math.round(data[i + 1] * alpha + 255 * (1 - alpha)),
      Math.round(data[i + 2] * alpha + 255 * (1 - alpha)),
    ];
  };
  const refDiffRows = (before, after, out) => {
    let changed = 0;
    for (let i = 0; i < out.length; i += 4) {
      const a = refComposite(before, i), b = refComposite(after, i);
      if (a[0] !== b[0] || a[1] !== b[1] || a[2] !== b[2]) {
        out[i] = 255; out[i + 1] = 77; out[i + 2] = 109; out[i + 3] = 255;
        changed++;
      } else {
        const grey = Math.round(b[0] * 0.2126 + b[1] * 0.7152 + b[2] * 0.0722);
        out[i] = grey; out[i + 1] = grey; out[i + 2] = grey; out[i + 3] = 80;
      }
    }
    return changed;
  };

  // 1. All 256 alpha values 0..255 with varying RGB channels (unchanged and changed).
  const count = 256 * 2;
  const before = new Uint8ClampedArray(count * 4);
  const after = new Uint8ClampedArray(count * 4);
  for (let a = 0; a < 256; a++) {
    const r = (a * 37) & 255, g = (a * 73 + 11) & 255, b = (a * 131 + 29) & 255;
    const sameIdx = a * 4;
    before[sameIdx] = r; before[sameIdx + 1] = g; before[sameIdx + 2] = b; before[sameIdx + 3] = a;
    after[sameIdx] = r; after[sameIdx + 1] = g; after[sameIdx + 2] = b; after[sameIdx + 3] = a;

    const diffIdx = (256 + a) * 4;
    before[diffIdx] = r; before[diffIdx + 1] = g; before[diffIdx + 2] = b; before[diffIdx + 3] = a;
    after[diffIdx] = (r + 17) & 255; after[diffIdx + 1] = (g + 41) & 255; after[diffIdx + 2] = (b + 89) & 255; after[diffIdx + 3] = 255 - a;
  }
  const actual = new Uint8ClampedArray(before.length);
  const expected = new Uint8ClampedArray(before.length);
  assert.equal(core.diffRows(before, after, actual), refDiffRows(before, after, expected));
  assert.deepEqual(actual, expected);

  // 2. Transparent (alpha=0) vs opaque white ([255, 255, 255, 255]) treated as unchanged white grey.
  const tVsWBefore = new Uint8ClampedArray([12, 34, 56, 0, 255, 255, 255, 255]);
  const tVsWAfter = new Uint8ClampedArray([255, 255, 255, 255, 98, 76, 54, 0]);
  const tVsWOut = new Uint8ClampedArray(8);
  assert.equal(core.diffRows(tVsWBefore, tVsWAfter, tVsWOut), 0);
  assert.deepEqual([...tVsWOut], [255, 255, 255, 80, 255, 255, 255, 80]);

  // 3. Partial-alpha pixels compositing to the same white-backed RGB vs different RGB.
  // [0, 0, 0, 128] over white => round(0 + 255 * 127/255) = 127; opaque [127, 127, 127, 255] => 127.
  const partialBefore = new Uint8ClampedArray([0, 0, 0, 128, 0, 0, 0, 128]);
  const partialAfter = new Uint8ClampedArray([127, 127, 127, 255, 128, 127, 127, 255]);
  const partialOut = new Uint8ClampedArray(8);
  const partialRef = new Uint8ClampedArray(8);
  assert.equal(core.diffRows(partialBefore, partialAfter, partialOut), 1);
  assert.equal(refDiffRows(partialBefore, partialAfter, partialRef), 1);
  assert.deepEqual(partialOut, partialRef);

  // 4. Buffer aliasing: out === before and out === after produce exact results.
  const aliasA = new Uint8ClampedArray(before);
  const aliasB = new Uint8ClampedArray(after);
  assert.equal(core.diffRows(aliasA, after, aliasA), refDiffRows(before, after, expected));
  assert.deepEqual(aliasA, expected);
  assert.equal(core.diffRows(before, aliasB, aliasB), refDiffRows(before, after, expected));
  assert.deepEqual(aliasB, expected);
});
