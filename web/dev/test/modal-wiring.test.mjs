// FT54-01/03 wiring: the dialogs with long free text keep a draft per kind, and
// every caller that does more after its modal() resolves also does it from
// onLate, so 「后台继续」 never drops those steps. Behaviour itself is covered
// by e2e-modal-draft.mjs (all of modal()) and e2e-task-flow.mjs (新建任务).
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';

const src = (f) => fs.readFileSync(new URL('../../js/' + f, import.meta.url), 'utf8');

test('long-text dialogs pass a draftKey', () => {
  for (const [file, key] of [
    ['tasks.js', "draftKey: 'new-task'"], ['fork.js', "draftKey: 'fork:' + src.draftId"], ['race.js', "draftKey: 'race'"],
    ['quickcommands.js', "draftKey: 'quick-command:'"], ['heal.js', "draftKey: 'heal-rules'"],
    ['worktreesetup.js', "draftKey: 'worktree-setup:'"], ['tasks.js', 'draftKey: `task-requirement:'],
  ]) assert.ok(src(file).includes(key), `${file}: ${key}`);
});

test('callers with steps after modal() run them from onLate too', () => {
  // ext/tracker.js: 0 since FT116-01, its create goes through tasks.js's 新建任务.
  for (const [file, count] of [['tasks.js', 3], ['review.js', 1], ['race.js', 1], ['sidebar.js', 3], ['ext/tracker.js', 0], ['ext/scm.js', 1]]) {
    assert.equal(src(file).match(/onLate: /g)?.length || 0, count, file);
  }
});
