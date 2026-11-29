// node --test web/dev/test/ — recipe-model.js (feat/agent-recipes), the JS
// mirror of internal/quickcommands/recipe.go: token grammar, whitelist and
// the no-silent-blank missing-variable rule.
import test from 'node:test';
import assert from 'node:assert/strict';
import {
  RECIPE_VARS, extractVars, renderRecipe, missingRecipeText,
  buildRecipeValues, pickBranch, pickSelection,
} from '../../js/recipe-model.js';

test('extractVars: distinct names in first-use order; plain text has none', () => {
  assert.deepEqual(extractVars('没有变量').vars, []);
  assert.deepEqual(extractVars('{branch}{file}{branch}').vars, ['branch', 'file']);
  assert.deepEqual(extractVars('{workspace} 的 {mr}').vars, ['workspace', 'mr']);
  // Uppercase and suffixed braces are literal text, not variables.
  assert.deepEqual(extractVars('{BRANCH} {branch2} {}').vars, []);
});

test('extractVars: an unknown name is reported once for save-time validation', () => {
  assert.equal(extractVars('看 {nope}').unknown, 'nope');
  assert.deepEqual(extractVars('看 {nope}').vars, []);
});

test('the whitelist is exactly the five documented variables', () => {
  assert.deepEqual(Object.keys(RECIPE_VARS).sort(), ['branch', 'file', 'mr', 'selection', 'workspace']);
});

test('renderRecipe: fills every token, including repeats', () => {
  const r = renderRecipe('在 {workspace} 修 {branch}', { workspace: 'ws-1', branch: 'feat/x' });
  assert.equal(r.text, '在 ws-1 修 feat/x');
  assert.deepEqual(r.missing, []);
  assert.equal(renderRecipe('{branch} {branch}', { branch: 'b' }).text, 'b b');
});

test('renderRecipe: a missing or empty value fails with sorted names and no text', () => {
  const r = renderRecipe('看 {file} 和 {selection}', { file: '/a.go' });
  assert.equal(r.text, '');
  assert.deepEqual(r.missing, ['selection']);
  const both = renderRecipe('{mr}{file}', {});
  assert.deepEqual(both.missing, ['file', 'mr']);
  assert.equal(renderRecipe('{branch}', { branch: '   ' }).missing.includes('branch'), true);
});

test('renderRecipe: an unknown token is reported, not rendered', () => {
  const r = renderRecipe('{nope}', {});
  assert.equal(r.unknown, 'nope');
  assert.equal(r.text, '');
});

test('missingRecipeText names every absent variable', () => {
  assert.equal(missingRecipeText(['file', 'mr']), '配方缺少变量：{file}、{mr}');
});

test('buildRecipeValues: only non-empty strings become values', () => {
  const v = buildRecipeValues({ branch: 'b', file: '', selection: '   ', workspace: 'w', mr: undefined });
  assert.deepEqual(v, { branch: 'b', workspace: 'w' });
});

test('pickBranch: direct root, containing root, then first root; git map fallback', () => {
  const roots = [
    { path: '/repo/a', git: { branch: 'feat-a' } },
    { path: '/repo/b', git: null },
  ];
  const gitMap = new Map([['/repo/b', { branch: 'feat-b' }]]);
  assert.equal(pickBranch(roots, gitMap, '/repo/a'), 'feat-a');
  assert.equal(pickBranch(roots, gitMap, '/repo/a/sub/dir'), 'feat-a');
  assert.equal(pickBranch(roots, gitMap, '/repo/b/sub'), 'feat-b');
  assert.equal(pickBranch(roots, new Map(), '/repo/b/sub'), ''); // no branch anywhere
  assert.equal(pickBranch(roots, gitMap, ''), 'feat-a'); // first root default
  assert.equal(pickBranch([], new Map(), '/x'), '');
});

test('pickSelection: editor selection wins over the terminal selection', () => {
  assert.equal(pickSelection({ editorText: 'code', terminalText: 'term' }), 'code');
  assert.equal(pickSelection({ editorText: '  ', terminalText: 'term' }), 'term');
  assert.equal(pickSelection({ editorText: '', terminalText: '' }), '');
});
