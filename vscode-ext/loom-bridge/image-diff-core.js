// Pure image-diff decisions shared by Argo's page and the VS Code webview.
// The two runtime packages carry byte-identical copies (web/js and
// vscode-ext/loom-bridge); web/dev/test/image-diff.test.mjs guards the drift.
// No DOM and no I/O here, so `node --test` covers every rule.

export const IMAGE_EXT = /\.(png|jpe?g|gif|webp|svg)$/i;
export const isImagePath = (path) => IMAGE_EXT.test(String(path || ''));

const MIME_BY_EXT = { png: 'image/png', jpg: 'image/jpeg', jpeg: 'image/jpeg', gif: 'image/gif', webp: 'image/webp', svg: 'image/svg+xml' };
export function mimeFor(path) {
  const ext = /\.([^.]+)$/.exec(String(path || ''))?.[1]?.toLowerCase();
  return MIME_BY_EXT[ext] || '';
}

// sniffMime reads the actual bytes: a .png holding HTML must not become an
// <img> source. SVG counts only with an <svg> root, never by extension.
export function sniffMime(bytes) {
  const b = bytes instanceof Uint8Array ? bytes : new Uint8Array(bytes || []);
  const starts = (sig, at = 0) => {
    if (b.length < at + sig.length) return false;
    for (let i = 0; i < sig.length; i++) if (b[at + i] !== sig[i]) return false;
    return true;
  };
  if (starts([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a])) return 'image/png';
  if (starts([0xff, 0xd8, 0xff])) return 'image/jpeg';
  if (starts([0x47, 0x49, 0x46, 0x38, 0x37, 0x61]) || starts([0x47, 0x49, 0x46, 0x38, 0x39, 0x61])) return 'image/gif';
  if (b.length >= 12 && starts([0x52, 0x49, 0x46, 0x46]) && starts([0x57, 0x45, 0x42, 0x50], 8)) return 'image/webp';
  let text = '';
  try { text = new TextDecoder('utf-8', { fatal: false }).decode(b.subarray(0, Math.min(b.length, 2048))); } catch { return ''; }
  text = text.replace(/^﻿/, '');
  if (/^\s*(?:<\?xml[^>]*\?>\s*)?(?:(?:<!--[\s\S]*?-->|<!DOCTYPE[^>]*>)\s*)*<svg[\s>]/i.test(text)) return 'image/svg+xml';
  return '';
}

export const clampZoom = (zoom) => Math.max(0.05, Math.min(8, Number(zoom) || 1));

// Fit without enlarging small images. Side-by-side gives each image half
// the width; overlay and diff use the largest canvas on both axes.
export function fitScale(images, viewport, sideBySide) {
  const list = (images || []).filter((x) => x && x.width > 0 && x.height > 0);
  if (!list.length || !(viewport?.width > 0) || !(viewport?.height > 0)) return 1;
  const width = sideBySide && list.length > 1 ? viewport.width / 2 : viewport.width;
  let scale = 1;
  for (const image of list) scale = Math.min(scale, width / image.width, viewport.height / image.height);
  return clampZoom(Math.max(0.01, scale));
}

// commonSize is the shared stage of overlay and diff: both images are drawn
// at the same scale into a box as large as the largest side, aligned at the
// top-left. An image that only exists on one side leaves the rest empty.
export function commonSize(a, b, maxSide = 4096, maxPixels = 16 * 1024 * 1024) {
  const width = Math.max(1, Math.floor(Number(a?.width) || 0), Math.floor(Number(b?.width) || 0));
  const height = Math.max(1, Math.floor(Number(a?.height) || 0), Math.floor(Number(b?.height) || 0));
  const scale = Math.min(1, maxSide / width, maxSide / height, Math.sqrt(maxPixels / (width * height)));
  return { width, height, scale };
}

// Pixel work is deliberately bounded and done only on demand. The original
// images still drive side-by-side and overlay at every zoom level.
export function diffSize(width, height, maxSide = 2048, maxPixels = 4 * 1024 * 1024) {
  width = Math.max(1, Math.floor(Number(width) || 1));
  height = Math.max(1, Math.floor(Number(height) || 1));
  const scale = Math.min(1, maxSide / width, maxSide / height, Math.sqrt(maxPixels / (width * height)));
  return { width: Math.max(1, Math.round(width * scale)), height: Math.max(1, Math.round(height * scale)), scaled: scale < 1 };
}

// One chunk of rows: unchanged pixels become a quiet grayscale of the
// modified image; changed pixels are opaque red. RGB behind full alpha is
// ignored by compositing first, so invisible bytes do not create changes.
export function diffRows(before, after, out) {
  if (before.length !== after.length || after.length !== out.length || out.length % 4) throw new Error('差异像素缓冲区尺寸不一致');
  let changed = 0;
  const len = out.length;
  for (let i = 0; i < len; i += 4) {
    const ba = before[i + 3];
    const aa = after[i + 3];
    if (ba === 255 && aa === 255) {
      const ar = after[i], ag = after[i + 1], ab = after[i + 2];
      if (before[i] !== ar || before[i + 1] !== ag || before[i + 2] !== ab) {
        out[i] = 255; out[i + 1] = 77; out[i + 2] = 109; out[i + 3] = 255;
        changed++;
      } else {
        const grey = Math.round(ar * 0.2126 + ag * 0.7152 + ab * 0.0722);
        out[i] = grey; out[i + 1] = grey; out[i + 2] = grey; out[i + 3] = 80;
      }
      continue;
    }
    if (ba === 0 && aa === 0) {
      out[i] = 255; out[i + 1] = 255; out[i + 2] = 255; out[i + 3] = 80;
      continue;
    }
    let br, bg, bb;
    if (ba === 255) {
      br = before[i]; bg = before[i + 1]; bb = before[i + 2];
    } else if (ba === 0) {
      br = 255; bg = 255; bb = 255;
    } else {
      const alpha = ba / 255;
      const inv = 255 * (1 - alpha);
      br = Math.round(before[i] * alpha + inv);
      bg = Math.round(before[i + 1] * alpha + inv);
      bb = Math.round(before[i + 2] * alpha + inv);
    }
    let ar, ag, ab;
    if (aa === 255) {
      ar = after[i]; ag = after[i + 1]; ab = after[i + 2];
    } else if (aa === 0) {
      ar = 255; ag = 255; ab = 255;
    } else {
      const alpha = aa / 255;
      const inv = 255 * (1 - alpha);
      ar = Math.round(after[i] * alpha + inv);
      ag = Math.round(after[i + 1] * alpha + inv);
      ab = Math.round(after[i + 2] * alpha + inv);
    }
    if (br !== ar || bg !== ag || bb !== ab) {
      out[i] = 255; out[i + 1] = 77; out[i + 2] = 109; out[i + 3] = 255;
      changed++;
    } else {
      const grey = Math.round(ar * 0.2126 + ag * 0.7152 + ab * 0.0722);
      out[i] = grey; out[i + 1] = grey; out[i + 2] = grey; out[i + 3] = 80;
    }
  }
  return changed;
}

// diffSummary is the status line under a finished difference canvas.
export function diffSummary(changed, total) {
  const percent = total > 0 ? (changed / total) * 100 : 0;
  const text = changed
    ? `${changed} 个像素不同（${percent < 0.01 ? '<0.01' : percent.toFixed(2)}%）`
    : '没有像素差异';
  return { changed, total, percent, text };
}
