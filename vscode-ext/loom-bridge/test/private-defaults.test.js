'use strict';
const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');

const root = path.join(__dirname, '..');
const pkg = JSON.parse(fs.readFileSync(path.join(root, 'package.json'), 'utf8'));
const defaults = pkg.contributes.configurationDefaults;
const source = fs.readFileSync(path.join(root, 'extension.js'), 'utf8');

test('private editor defaults use the supported configurationDefaults mechanism', () => {
  const expected = {
    'chat.disableAIFeatures': true,
    'workbench.secondarySideBar.defaultVisibility': 'hidden',
    'window.commandCenter': false,
    'workbench.layoutControl.enabled': false,
    'workbench.sideBar.location': 'right',
    'workbench.activityBar.location': 'default',
    'workbench.startupEditor': 'none',
    // E-08: Monaco's blinking cursor is the measured idle cost of an open editor.
    'editor.cursorBlinking': 'solid',
  };
  for (const [key, value] of Object.entries(expected)) {
    assert.deepEqual(defaults[key], value, key);
  }
  // scope 2 is rejected by VS Code's configurationDefaults handler; keep it
  // out rather than adding a key that silently does nothing.
  assert.equal(Object.hasOwn(defaults, 'workbench.welcomePage.walkthroughs.openOnInstall'), false);

  const watchEx = defaults['files.watcherExclude'] || {};
  for (const key of [
    '**/.git/objects/**',
    '**/.git/subtree-cache/**',
    '**/node_modules/**',
    '**/.build/**',
    '**/target/**',
    '**/dist/**',
    '**/.venv/**',
    '**/.claude/projects/**',
    '**/.codex/sessions/**',
    'repos/*/worktrees/**',
  ]) {
    assert.equal(watchEx[key], true, `files.watcherExclude[${key}]`);
  }
});

test('extension does not write shared user settings during activation', () => {
  assert.doesNotMatch(source, /ConfigurationTarget\.Global/);
  assert.doesNotMatch(source, /applyPrivateEditorSettings/);
  assert.doesNotMatch(source, /private-settings/);
});
