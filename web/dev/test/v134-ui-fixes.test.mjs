import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';

const readJS = (file) => fs.readFileSync(new URL(`../../js/${file}`, import.meta.url), 'utf8');
const readCSS = (file) => fs.readFileSync(new URL(`../../css/${file}`, import.meta.url), 'utf8');

test('Specs #1, #2, #3: contextMenu/modal stacking & Mod+W, Settings/Overview closeTab & centerVisible, and checkpoints removeFromAll guards', () => {
  const uiSrc = readJS('ui.js');
  assert.match(uiSrc, /if \(menuOpen\(\)\)\s*\{\s*if \(id === 'closeTab'\) closeMenu\('escape'\);\s*return true;\s*\}/);
  assert.match(uiSrc, /if \(menuEl && menuEl\.isConnected === false\) menuEl = null;/);
  assert.match(readJS('commands.js'), /const overlayOpen = dialogOpen\(\) \|\| menuOpen\(\);/);

  const mainSrc = readJS('main.js');
  assert.match(mainSrc, /const centerVisible = \(\) => needCtx\(\) && !settings\.settingsOpen\(\) && !overview\.overviewOpen\(\);/);
  assert.match(mainSrc, /if \(settings\.settingsOpen\(\)\) \{ settings\.closeSettings\(\); return true; \}/);
  assert.match(mainSrc, /if \(overview\.overviewOpen\(\)\) \{ overview\.closeOverview\(\); return true; \}/);

  const ckSrc = readJS('checkpoints.js');
  assert.match(ckSrc, /async function removeFromAll\(hostApi, repo, rel, guard = null\)/);
  assert.match(ckSrc, /if \(!isOpen\(\)\)\s*\{\s*toast\(`已从 \$\{res\.checkpoints\} 个检查点中移除 \$\{rel\}`\);/);
});

test('Specs #4, #5, #6: termhints visibility/focus guards, browser popover & restore-bar z-index 850, and leave.js host scoping', () => {
  const thSrc = readJS('termhints.js');
  assert.match(thSrc, /if \(!stillFocused\(focus\) \|\| !paneReady\(pane\) \|\| dialogOpen\(\) \|\| menuOpen\(\)\) return false;/);
  assert.match(thSrc, /if \(restore && s\.pane\.term === s\.term && paneReady\(s\.pane\) && !dialogOpen\(\) && !menuOpen\(\)\) s\.pane\.focus\(\);/);

  assert.match(readCSS('browser.css'), /\.bw-history-popover\s*\{\s*position:fixed;\s*z-index:850;/);
  assert.match(readCSS('app.css'), /\.restore-bar\s*\{\s*position:\s*fixed;[^}]*z-index:\s*850;/);
  const bwSrc = readJS('browser.js');
  assert.doesNotMatch(bwSrc, /div\.menu\.bw-history-popover/);
  assert.match(bwSrc, /\(document\.getElementById\('overlays'\) \|\| document\.body\)\.append\(pop\)/);

  const leaveSrc = readJS('leave.js');
  assert.doesNotMatch(leaveSrc, /\bapi\.enqueue\(/);
  assert.match(leaveSrc, /if \(leftKey\) store\.remove\(leftKey\);/);
  assert.match(leaveSrc, /bus\.on\('hosts-removed'/);
});

test('Specs #7, #8, #9: agents closeHost & model/resume guards, agent-history/session-view host scoping, and compact drawer Escape IME/clear', () => {
  const agSrc = readJS('agents.js');
  assert.match(agSrc, /export function closeHost\(hostID\)/);
  assert.match(agSrc, /apiFor\(hostID\)\.switchModel\(a\.run, model\)/);
  assert.match(readJS('main.js'), /agents\.closeHost\(id\);/);

  const ahSrc = readJS('agent-history.js');
  assert.match(ahSrc, /picked\.get\(`\$\{host\}\\0\$\{vaultKey\(s\)\}`\)/);
  assert.match(readJS('session-view.js'), /hostClientApi\(\)\s*\{\s*return typeof apiFor === 'function' \? apiFor\(this\.answerHostID\) : api;\s*\}/);

  assert.match(readJS('main.js'), /event\.key !== 'Escape' \|\| event\.defaultPrevented \|\| isImeOwned\(event\)/);
  assert.match(readJS('file-explorer.js'), /if \(e\.key === 'Escape' && search\.value\) \{ e\.stopPropagation\?\.\(\); search\.value = ''; refreshFiles\(\); \}/);
  assert.match(readJS('sidebar.js'), /if \(searchIme\?\.ownsKeyDown\(e\)\) \{ if \(e\.key === 'Escape'\) e\.stopPropagation\?\.\(\); return; \}/);
});
