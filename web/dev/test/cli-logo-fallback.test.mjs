import test from 'node:test';
import assert from 'node:assert/strict';
import { cliLogo } from '../../js/util.js';
import { CLI_BRAND_PATHS } from '../../js/cli-brand-icons.js';

test('inline brand marks are independent, decorative and fall back to the actual engine', (t) => {
  const previous = globalThis.document;
  t.after(() => {
    if (previous === undefined) delete globalThis.document;
    else globalThis.document = previous;
  });
  let count = 0;
  globalThis.document = {
    createElementNS(namespace, tag) {
      assert.equal(namespace, 'http://www.w3.org/2000/svg');
      assert.equal(tag, 'svg');
      count++;
      return {
        dataset: {},
        setAttribute(name, value) { this[name] = value; },
        cloneNode(deep) { assert.ok(deep); return { ...this, dataset: { ...this.dataset } }; },
      };
    },
  };
  for (const brand of Object.keys(CLI_BRAND_PATHS)) {
    const logo = cliLogo(brand, 'other');
    assert.equal(logo.dataset.cli, brand);
    assert.equal(logo['aria-hidden'], 'true');
    assert.equal(logo.viewBox, '0 0 24 24');
    assert.match(logo.innerHTML, /<path/);
    logo.dataset.cli = 'changed';
    assert.equal(cliLogo(brand).dataset.cli, brand);
  }
  assert.equal(count, Object.keys(CLI_BRAND_PATHS).length);
  assert.equal(cliLogo('agy-real', 'gemini').dataset.cli, 'agy');
  assert.notEqual(cliLogo('agy').innerHTML, cliLogo('gemini').innerHTML);
  assert.equal(cliLogo('custom', 'codex').dataset.cli, 'codex');
  assert.equal(cliLogo('', 'claude').dataset.cli, 'claude');
  for (const name of ['', 'custom', 'unrecognized']) {
    assert.equal(cliLogo(name)._childrenSignature, 'icon:terminal');
  }
});
