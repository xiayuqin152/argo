// Common cause of H1/H2/M4/M5: a bridge message about a host's resource must
// name that host explicitly. The shell routes exactly these by `hostID`
// (HostRoute.target) and drops a message without one; the page must not let
// `post` fill in whatever host happens to be focused.
// node --test web/dev/test/bridge-hostid.test.mjs
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '../..', 'js');
// bridge.js only reads the DOM in its plain-browser fallbacks.
globalThis.window ??= { addEventListener() {} };
globalThis.document ??= { title: '', addEventListener() {}, visibilityState: 'visible' };
const { HOST_BOUND, post } = await import('../../js/bridge.js');

test('a host-bound message without hostID is refused, with one it is accepted', () => {
  for (const type of HOST_BOUND) {
    assert.throws(() => post({ type }), /hostID/, `${type} must name its host`);
    assert.doesNotThrow(() => post({ type, hostID: '11111111-1111-4111-8111-111111111111' }), `${type} with hostID`);
  }
  // Window-level messages keep the focused-host default; they are not about one
  // host's resource.
  for (const type of ['notify', 'setTitle', 'badge', 'hostResources', 'perfSnapshot']) {
    assert.doesNotThrow(() => post({ type, title: 'x', count: 0, id: 1 }));
  }
});

// Every call site writes the field itself or spreads a local scope object that
// contains it. An artifact call hides its fields in a spread, so
// artifact-native.js checks `fields.hostID` before posting.
function files(dir) {
  const out = [];
  for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
    const full = path.join(dir, entry.name);
    if (entry.isDirectory()) out.push(...files(full));
    else if (entry.name.endsWith('.js')) out.push(full);
  }
  return out;
}

const CALL = /\b(?:post|nativePost|nativeAction)\(\{\s*type:\s*'([A-Za-z]+)'([\s\S]*?)\}\)/g;
const OBJECT = /\b(?:const|let|var)\s+([A-Za-z_$][\w$]*)\s*=\s*\{([^{}]*)\}/g;

function hostScopes(source) {
  const names = new Set();
  for (const m of source.matchAll(OBJECT)) {
    if (/(?:^|,)\s*hostID\s*(?::|,|$)/.test(m[2])) names.add(m[1]);
  }
  return names;
}

test('every host-bound call site names hostID in the message it builds', () => {
  const bad = [];
  for (const file of files(ROOT)) {
    const rel = path.relative(ROOT, file).split(path.sep).join('/');
    const source = fs.readFileSync(file, 'utf8');
    const scopes = hostScopes(source);
    for (const m of source.matchAll(CALL)) {
      const [, type, rest] = m;
      const spread = [...rest.matchAll(/\.\.\.([A-Za-z_$][\w$]*)/g)].some((s) => scopes.has(s[1]));
      if (HOST_BOUND.has(type) && !/\bhostID\b/.test(rest) && !spread) bad.push(`${rel}: ${type}`);
    }
  }
  assert.deepEqual(bad, []);
});
