// Regression tests for layout-model byte limits, sanitization, and layout-sync-model tree operations.
import test from 'node:test';
import assert from 'node:assert/strict';
import { makeNativeLayout, snapshotJsonBytes } from '../../js/layout-model.js';
import { syncLayout, syncFingerprint, applySyncLayout } from '../../js/layout-sync-model.js';

test('snapshotJsonBytes handles undefined, circular structures, and UTF-8 multi-byte payloads', () => {
  assert.equal(snapshotJsonBytes(undefined), 0);
  const circular = {};
  circular.self = circular;
  assert.equal(snapshotJsonBytes(circular), Infinity);
  const ascii = { hostID: 'h1', text: 'abc' };
  const utf8 = { hostID: 'h1', text: '中文' };
  assert.equal(snapshotJsonBytes(ascii), Buffer.byteLength(JSON.stringify(ascii), 'utf8'));
  assert.equal(snapshotJsonBytes(utf8), Buffer.byteLength(JSON.stringify(utf8), 'utf8'));
});

test('makeNativeLayout enforces 1 MiB UTF-8 byte boundary across fast and exact UTF-8 paths', () => {
  const mk = (count, str) => makeNativeLayout({
    hostID: 'host-a',
    savedAt: 1,
    lastWs: 'w1',
    workspaces: {
      w1: {
        savedAt: 1,
        ui: {
          ctx: 'root:/a',
          selected: Array.from({ length: count }, () => str),
        },
      },
    },
  });
  // Fits easily (fast UTF-16 <= MAX/3 path)
  assert.ok(mk(10, 'a'.repeat(100)));
  // In the exact UTF-8 verification band (UTF-16 length between 349KB and 1MB):
  // ~400KB of ASCII fits (< 1MB UTF-8)
  const asciiMid = mk(50, 'a'.repeat(8000));
  assert.ok(asciiMid);
  assert.ok(snapshotJsonBytes(asciiMid) <= (1 << 20));
  // ~400K CJK chars (~1.2MB UTF-8) must be rejected despite UTF-16 length < 1M
  assert.equal(mk(50, '中'.repeat(8000)), null);
  // Over 1M UTF-16 chars (fast reject path)
  assert.equal(mk(140, 'a'.repeat(8000)), null);
  // Invalid workspace id rejects
  assert.equal(makeNativeLayout({ hostID: 'host-a', savedAt: 1, workspaces: { 'bad/id': { savedAt: 1, ui: {} } } }), null);
});

test('syncFingerprint preserves null trees and applySyncLayout counts skipped terminals in one pass', () => {
  const leaf = (id) => ({ k: 'terminal', id });
  const split = (a, b) => ({ d: 'h', r: 0.5, a, b });
  const snap = syncLayout({
    ctx: 'root:/a',
    contexts: {
      'root:/a': {
        active: 't1',
        tabs: [
          { id: 't1', tree: split(leaf('1'), split(leaf('2'), leaf('3'))), focus: 'terminal:2' },
          { id: 't2', tree: leaf('4'), focus: 'terminal:4' },
        ],
      },
    },
  });
  const fpAll = syncFingerprint(snap, null);
  const fpLive = syncFingerprint(snap, new Set(['1', '2', '3', '4']));
  assert.equal(fpAll, fpLive);
  // Missing tree stays null (omitted from fingerprint) even when live is null.
  assert.equal(syncFingerprint({ ctx: null, contexts: { 'root:/a': { tabs: [{ id: 'empty', tree: null }] } } }, null), '[]');
  const { ui, skipped } = applySyncLayout({ ctx: 'root:/a', contexts: {} }, snap, new Set(['1', '3']));
  assert.equal(skipped, 2);
  assert.deepEqual(ui.contexts['root:/a'].tabs, [
    { id: 't1', tree: split(leaf('1'), leaf('3')), focus: 'terminal:1' },
  ]);
});
