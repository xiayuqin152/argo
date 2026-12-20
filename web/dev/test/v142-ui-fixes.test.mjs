import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';

const readJS = (file) => fs.readFileSync(new URL(`../../js/${file}`, import.meta.url), 'utf8');
const readCSS = (file) => fs.readFileSync(new URL(`../../css/${file}`, import.meta.url), 'utf8');

test('Spec #1: tabsearch.js binds document capture-phase keydown, guards loose-focus Delete/Backspace, and keeps focus inside .tbs', () => {
  const src = readJS('tabsearch.js');
  assert.match(src, /document\.addEventListener\('keydown', onKey, true\);/);
  assert.match(src, /const inRow = !inInput && box\.contains\(targetEl\) && !!targetEl\?\.closest\?\.\('li\[role="option"\]'\);/);
  assert.match(src, /else if \(\(e\.key === 'Delete' \|\| e\.key === 'Backspace'\) && inRow\)/);
  assert.match(src, /if \(!box\.contains\(document\.activeElement\)\) input\.focus\(\);/);
});

test('Spec #2: .usage-pop stacks at z-index 1000 with sibling yield and closes on settings/overview/floating-terminal transitions', () => {
  const css = readCSS('app.css');
  const termSrc = readJS('terminals.js');
  assert.match(css, /\.usage-pop\s*\{\s*position:\s*fixed;\s*z-index:\s*1000;/);
  assert.match(css, /\.usage-pop:has\(~\s*\.backdrop\),\s*\.usage-pop:has\(~\s*\.usage-backdrop\),\s*\.usage-pop:has\(~\s*\.monitor-backdrop\)\s*\{\s*z-index:\s*850;\s*\}/);
  assert.match(termSrc, /bus\.on\('settings-visibility',\s*\(open\)\s*=>\s*\{\s*if \(open\) closeUsagePopover\(\);\s*\}\);/);
  assert.match(termSrc, /bus\.on\('overview-visibility',\s*\(open\)\s*=>\s*\{\s*if \(open\) closeUsagePopover\(\);\s*\}\);/);
  assert.match(termSrc, /bus\.on\('floating-terminal',\s*\(st\)\s*=>\s*\{/);
});

test('Spec #3: scheduled.js openNotice/openRunFromNotice enforce originHost, navigationIntent, live dedupe, and hosts-removed cleanup', () => {
  const src = readJS('scheduled.js');
  assert.match(src, /const originHost = activeHostID\(\);/);
  assert.match(src, /navigationIntent:\s*intent/);
  assert.match(src, /bus\.on\('hosts-removed',\s*\(ids\)\s*=>\s*\{/);
  assert.match(src, /if \(lastNotice\?\.hostID === id\) lastNotice = null;/);
});

test('Spec #4: ui.js honors data-local-escape for TeamReportSearch and board.js / team-report-search.js opt out of modal draft trap', () => {
  const uiSrc = readJS('ui.js');
  const trsSrc = readJS('team-report-search.js');
  const boardSrc = readJS('board.js');
  assert.match(uiSrc, /if \(!pending && box\.contains\(e\.target\) && e\.target\?\.dataset\?\.localEscape\) return;/);
  assert.match(trsSrc, /dataset:\s*\{\s*key:\s*'team-report-query',\s*localEscape:\s*'1'\s*\}/);
  assert.match(trsSrc, /e\.preventDefault\(\);\s*e\.stopPropagation\(\);\s*this\.close\(\);/);
  assert.match(trsSrc, /h\('div\.session-reports',\s*\{\s*dataset:\s*\{\s*draft:\s*'off'\s*\}\s*\}/);
  assert.match(boardSrc, /h\('div\.race-body',\s*\{\s*dataset:\s*\{\s*draft:\s*'off'\s*\}\s*\}/);
});

test('Spec #5: agent-approvals.js and agent-chat.js expire stale pending approvals on reload instead of re-spawning allow/deny cards', async () => {
  const { approvalHarness, pending, flush } = await import('./approval-harness.mjs');
  const staleCreated = new Date(Date.now() - 60 * 60 * 1000).toISOString();
  const staleItem = pending('ap-stale', { createdAt: staleCreated });
  const freshCreated = new Date(Date.now() - 60 * 1000).toISOString();
  const freshItem = pending('ap-fresh', { createdAt: freshCreated });

  const h = approvalHarness([staleItem, freshItem]);
  const chat = h.chat();
  h.page.sock().up();
  h.page.frame('agent-approvals', '', staleItem);
  h.page.frame('agent-approvals', '', freshItem);
  await flush();

  // Only the fresh pending item spawns a persistent warning toast or inline chat card;
  // the 1-hour-old expired item does NOT pop up!
  assert.equal(h.pendingCards().length, 1);
  assert.equal(h.pendingCards()[0].body.dataset.approval, 'ap-fresh');
  assert.equal(chat.approvals.children.length, 1);
  assert.equal(chat.approvals.children[0].dataset.approval, 'ap-fresh');

  // When a live pending card transitions to status: 'expired', it shows '已过期' and retires in 5s:
  h.page.frame('agent-approvals', '', { ...freshItem, status: 'expired' });
  await flush();
  assert.equal(h.pendingCards().length, 0);
  assert.equal(chat.approvals.children[0].dataset.status, 'expired');
  assert.equal(h.toasts[0].timeout, 5000);
});

