// web/js/redact.js follows internal/redact case for case (D79, FT134-03):
// the same table Go and the Mac shell read.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import { redactText } from '../../js/redact.js';

const { cases } = JSON.parse(fs.readFileSync(new URL('../../../mac/Tests/LoomKitTests/Fixtures/redact.json', import.meta.url), 'utf8'));

test('every internal/redact case', () => {
  for (const c of cases) assert.equal(redactText(c.in), c.out, `${c.name}: ${c.in}`);
});

test('a private key can be masked repeatedly without growing its marker', () => {
  const key = '-----BEGIN PRIVATE KEY-----\n' + 'a'.repeat(64) + '\n-----END PRIVATE KEY-----';
  const masked = redactText(key);
  assert.equal(masked, '-----BEGIN PRIVATE KEY----- ***');
  assert.equal(redactText(masked), masked);
  assert.equal(redactText(redactText(masked)), masked);
});

test('prefilters and Uint8Array entropy scan preserve edge-case behavior', () => {
  // Query parameter ?t= and &t= are masked; standalone 't' is untouched.
  assert.equal(redactText('https://example.com/a?t=Abc123xyz'), 'https://example.com/a?t=***');
  assert.equal(redactText('https://example.com/a?x=1&T=Abc123xyz'), 'https://example.com/a?x=1&T=***');
  assert.equal(redactText('text test total t=Abc123xyz'), 'text test total t=Abc123xyz');

  // High-entropy assignment narrows [a, b] and re-slices; trailing slash does not overshoot.
  assert.equal(redactText('MY_SECRET_VAL=AbCdEf123456GhIjKl7890'), 'MY_SECRET_VAL=***');
  assert.equal(redactText('dir/AbCdEf123456GhIjKl7890/'), 'dir/***/');
  assert.equal(redactText('foo/bar/AbCdEf123456GhIjKl7890/ trailing/slash'), 'foo/bar/***/ trailing/slash');

  // Structural CLI flags keep exact order and case sensitivity.
  assert.equal(redactText('mysql -u root -pSecret123 && redis-cli -a RedisPass9 && docker login -p DockPass9'),
    'mysql -u root -p*** && redis-cli -a *** && docker login -p ***');

  // One-time code prefilter accepts mixed-case "CODE" and Chinese "验证码".
  assert.equal(redactText('Verification CODE: 482910'), 'Verification CODE: ***');
  assert.equal(redactText('验证码：918273'), '验证码：***');
});
