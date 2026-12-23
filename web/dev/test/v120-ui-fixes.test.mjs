// Regression coverage for v1.0.120 frontend fixes:
// 1. file-explorer.js: mid-flight file-selected during files-reveal stops deeper
//    subdirectory reads while still painting the tree so the panel never goes blank.
// 2. change-view.js & agent-chat.js: openTurnChanges supports floating Agent panes
//    across contexts/workspaces/hosts via source.valid, closes on hosts-removed and
//    terminal-disposed, and routes cross-scope file opens via open-in-workspace.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import { fixture, initialTree, entry, flush } from './support/file-browser-fixture.mjs';

const readText = (rel) => fs.readFileSync(new URL(rel, import.meta.url), 'utf8');

test('file-explorer.js: file-selected arriving mid files-reveal stops deeper reads and still repaints non-blank tree', async () => {
  const f = await fixture();
  const trees = () => f.reads.filter((r) => r.kind === 'tree');
  await initialTree(f, [entry('/fixture/repo-a/sub', { dir: true }), entry('/fixture/repo-a/sibling.js')]);

  // Trigger files-reveal for nested /fixture/repo-a/sub/deep/target.js (clears list during chooseRoot -> reset):
  f.bus.emit('files-reveal', { hostID: 'host-a', ws: 'ws-a', ctx: f.app.ui.ctx, path: '/fixture/repo-a/sub/deep/target.js' });
  const rootRead = trees().at(-1);

  // While rootRead is in flight, user selects sibling.js in the same repo:
  f.bus.emit('file-selected', { hostID: 'host-a', ws: 'ws-a', ctx: f.app.ui.ctx, path: '/fixture/repo-a/sibling.js' });

  const treeCountBeforeResolve = trees().length;
  rootRead.resolve({ items: [entry('/fixture/repo-a/sub', { dir: true }), entry('/fixture/repo-a/sibling.js')] });
  await flush();

  assert.equal(trees().length, treeCountBeforeResolve, 'superseded reveal does not fetch deeper /sub directory');
  const renderedRows = f.list.querySelectorAll('.files-row');
  assert.ok(renderedRows.length > 0, 'file explorer repaints tree instead of staying blank');
  const selectedRow = renderedRows.find((r) => r.dataset.path === '/fixture/repo-a/sibling.js');
  assert.ok(selectedRow);
  assert.equal(selectedRow.getAttribute('aria-selected'), 'true');
});

test('change-view.js & agent-chat.js: floating panes pass valid() predicate and cross-scope file open uses open-in-workspace', () => {
  const cvSrc = readText('../../js/change-view.js');
  assert.match(cvSrc, /inActiveScope\(\)/);
  assert.match(cvSrc, /typeof this\.source\.valid\s*===\s*'function'\s*\?\s*Boolean\(this\.source\.valid\(\)\)\s*:\s*this\.inActiveScope\(\)/);
  assert.match(cvSrc, /bus\.on\('hosts-removed'/);
  assert.match(cvSrc, /bus\.on\('terminal-disposed'/);
  assert.match(cvSrc, /bus\.emit\('open-in-workspace'/);

  const chatSrc = readText('../../js/agent-chat.js');
  assert.match(chatSrc, /openTurnChanges\(button\._changes,\s*\{\s*hostID,\s*ws,\s*ctx,\s*terminal,\s*valid:/);
});
