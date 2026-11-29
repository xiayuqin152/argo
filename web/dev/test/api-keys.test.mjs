// The api object in web/js/api.js is one literal that many branches add to.
// A key added twice is not an error in JavaScript: the later one silently
// wins, and every caller of the first gets the other endpoint (a merge once
// left two `leadPrompt` keys, so the settings page read a run's prompt).
import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';

test('api.js: every api method name is defined once', () => {
  const src = readFileSync(new URL('../../js/api.js', import.meta.url), 'utf8');
  const start = src.indexOf('export function createApi(hostClient) {');
  assert.ok(start >= 0, 'api object not found');
  const literal = src.indexOf('\n  return {', start);
  assert.ok(literal >= 0, 'api method table not found');
  const body = src.slice(literal, src.indexOf('\n  };', literal));
  const keys = [...body.matchAll(/^ {2}([A-Za-z_$][\w$]*)\s*:/gm)].map((m) => m[1]);
  assert.ok(keys.length > 100, `only ${keys.length} keys found: the scanner no longer matches the file`);
  const twice = keys.filter((k, i) => keys.indexOf(k) !== i);
  assert.deepEqual(twice, []);
});
