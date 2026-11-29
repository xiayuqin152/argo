import { test } from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import { cacheSoonText, cacheChip } from '../../js/usage.js';

// FT129-03: one case list for the page and LoomKit (CacheSoonTests).
const fixture = JSON.parse(fs.readFileSync(new URL('../../../mac/Tests/LoomKitTests/Fixtures/cache-soon.json', import.meta.url), 'utf8'));
const now = Date.parse(fixture.now);

for (const c of fixture.cases) {
  test(`cacheSoonText: ${c.name}`, () => {
    assert.equal(cacheSoonText(c.state, c.expiresAt, now), c.want);
  });
}

// Within the window the list hint and the pane head say the same minutes.
test('the list hint uses the pane head\'s minutes', () => {
  for (const c of fixture.cases.filter((x) => x.want)) {
    const chip = cacheChip({ state: c.state, usage: { cache: { expiresAt: c.expiresAt } } }, now);
    assert.equal(chip?.text, c.want, c.name);
  }
});
