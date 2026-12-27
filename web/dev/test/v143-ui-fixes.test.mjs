import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';

const readJS = (file) => fs.readFileSync(new URL(`../../js/${file}`, import.meta.url), 'utf8');

test('Spec #1: delegates-panel.js binds IME guard and 2-step Escape clear on .delegates-search', () => {
  const src = readJS('delegates-panel.js');
  assert.match(src, /import \{ createImeGuard, bindImeGuard \} from '\.\/ime\.js';/);
  assert.match(src, /if \(searchIme\.ownsKeyDown\(e\)\) \{\s*if \(e\.key === 'Escape'\) e\.stopPropagation\?\.\(\);\s*return;\s*\}/);
  assert.match(src, /if \(e\.key === 'Escape' && search\.value\) \{\s*e\.preventDefault\?\.\(\);\s*e\.stopPropagation\?\.\(\);\s*search\.value = '';\s*resetSearch\(false\);\s*\}/);
  assert.match(src, /bindImeGuard\(search, searchIme\);/);
});

test('Spec #2: read-only viewer modals mark selector and export-filter controls data-draft="off"', () => {
  assert.match(readJS('change-view.js'), /select\.text\.change-repo[\s\S]{0,80}dataset:\s*\{\s*draft:\s*'off'\s*\}/);
  assert.match(readJS('checkpoint-compare.js'), /div\.ck-snapshot-picker',\s*\{\s*dataset:\s*\{\s*draft:\s*'off'\s*\}\s*\}/);
  assert.match(readJS('digest.js'), /div\.dg-wrap',\s*\{\s*dataset:\s*\{\s*draft:\s*'off'\s*\}\s*\}/);
});
