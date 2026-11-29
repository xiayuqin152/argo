// 窗格临时放大：状态判定（不涉及 DOM，不改布局树）。
import test from 'node:test';
import assert from 'node:assert/strict';
import { startZoom, liveZoom, toggledZoom, paneZoomTitle, escRestoresZoom, ESC_OWNERS, HEAD_SKIP, ZOOM_HEADS } from '../../js/pane-zoom-model.js';

const L = ['terminal:1', 'terminal:2', 'terminal:3'];

test('放大只对分屏标签成立；新窗格加入后失效，被藏起来的窗格关掉不失效', () => {
  const z = startZoom('terminal:2', L);
  assert.equal(liveZoom(z, L), z);
  // 新开一个窗格（或别的标签并进来、Agent 的浏览器借进来）：放大结束，新窗格不会藏在看不见的地方
  assert.equal(liveZoom(z, [...L, 'terminal:4']), null);
  assert.equal(liveZoom(z, ['terminal:1', 'terminal:2', 'browser:9']), null);
  // 被藏起来的窗格关掉：放大的窗格还在、至少还有两个窗格，放大保持
  assert.equal(liveZoom(z, ['terminal:2', 'terminal:3']), z);
  assert.equal(liveZoom(z, ['terminal:1', 'terminal:2']), z);
  // 只剩被放大的窗格：没有可放大的了
  assert.equal(liveZoom(z, ['terminal:2']), null);
  // 被放大的窗格不在了
  assert.equal(liveZoom(z, ['terminal:1', 'terminal:3']), null);
  assert.equal(liveZoom(startZoom('terminal:9', L), L), null);
  assert.equal(liveZoom(startZoom('terminal:1', ['terminal:1']), ['terminal:1']), null);
  assert.equal(liveZoom(null, L), null);
  assert.equal(liveZoom(undefined, L), null);
});

test('切换：已放大则还原，否则放大当前窗格；单窗格标签不放大', () => {
  const z = toggledZoom(null, 'terminal:2', L);
  assert.deepEqual(z, startZoom('terminal:2', L));
  assert.equal(toggledZoom(z, 'terminal:2', L), null);
  // 放大着时从另一个窗格触发也是还原，不是换放大对象
  assert.equal(toggledZoom(z, 'terminal:1', L), null);
  assert.equal(toggledZoom(null, 'terminal:1', ['terminal:1']), null);
  assert.equal(toggledZoom(null, 'terminal:7', L), null);
  // 过期的放大状态（有新窗格加入）按「没有放大」处理，再触发就是重新放大
  const grown = [...L, 'terminal:4'];
  assert.deepEqual(toggledZoom(z, 'terminal:1', grown), startZoom('terminal:1', grown));
});

test('Esc 只在 Esc 没有别的归属时还原；终端屏幕、输入框、编辑器、菜单/对话框里归它们', () => {
  const base = { key: 'Escape', zoomed: 'terminal:2', defaultPrevented: false, inside: false };
  assert.equal(escRestoresZoom(base), true);
  assert.equal(escRestoresZoom({ ...base, key: 'Enter' }), false);
  assert.equal(escRestoresZoom({ ...base, zoomed: null }), false);
  assert.equal(escRestoresZoom({ ...base, defaultPrevented: true }), false);
  assert.equal(escRestoresZoom({ ...base, inside: true }), false);
  for (const sel of ['.xterm', 'input', 'textarea', '.cm-editor', '#overlays']) assert.ok(ESC_OWNERS.includes(sel), sel);
});

test('双击窗格头：按钮、操作区、输入框不触发', () => {
  for (const sel of ['button', '.acts', 'input', 'a']) assert.ok(HEAD_SKIP.includes(sel), sel);
  for (const sel of ['.pane-head', '.file-bar', '.bw-bar']) assert.ok(ZOOM_HEADS.includes(sel), sel);
  assert.equal(paneZoomTitle(true), '还原窗格');
  assert.equal(paneZoomTitle(false), '放大窗格');
});
