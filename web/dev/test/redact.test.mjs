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
