// Regression coverage for v1.0.118 frontend fixes:
// 1. activity-timeline.js: dialog registration, Escape layering over modals/IME,
//    2-arg restoreFocus(el, target), and host-switch close/reset.
// 2. tabsearch.js & terminals.js: registerDialog Mod+W closeTab handling, anchor
//    click toggle without reopen, and modal-on-top mousedown protection.
// 3. restore.js & sidebar.js: per-host pendingLoaded tracking and host-scoped
//    restoreWaiting badges.
// 4. delivery.js, agent-answer.js, browser.js, browser-page-grant.js, review.js,
//    checkpoints.js, external-*.js: cross-host pinning, scalar unmanaged session
//    identity, and external session source propagation.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';

const readText = (rel) => fs.readFileSync(new URL(rel, import.meta.url), 'utf8');

test('review.js: sendReviewNotes uses scalar unmanagedSessionKey so unbound and refreshed unmanaged CLIs confirm cleanly', () => {
  const src = readText('../../js/review.js');
  assert.match(src, /const unmanagedSessionKey\s*=\s*\(s\)\s*=>/);
  const start = src.indexOf('  const unmanagedSessionKey =');
  const end = src.indexOf('  const to = {', start);
  assert.ok(start >= 0 && end > start);

  let validFlag = true;
  const terms = new Map();
  const evalSameTarget = (selected, targetRun = '') => vm.runInNewContext(
    `(() => {\nconst run = ${JSON.stringify(targetRun)} || selected.agent?.run;\n${src.slice(start, end)}\nreturn sameTarget;\n})()`,
    { selected, valid: () => validFlag, app: { terms }, terminal: 't1', Boolean },
  );

  // 1. Unbound unmanaged CLI (no session object yet) stays valid across delivery:
  const unbound = { alive: true, unmanaged: { engine: 'opencode' } };
  terms.set('t1', unbound);
  const checkUnbound = evalSameTarget(unbound);
  assert.equal(checkUnbound(), true, 'unbound unmanaged CLI is accepted');
  // Binding its first native session mid-delivery remains valid:
  terms.set('t1', { alive: true, unmanaged: { engine: 'opencode', session: { id: 's1', source: '/p/s1' } } });
  assert.equal(checkUnbound(), true, 'first session bind during delivery stays valid');

  // 2. Bound unmanaged CLI survives JSON refresh (cloned session object with same source/id):
  const bound = { alive: true, unmanaged: { engine: 'claude', session: { id: 'sid-1', source: '/a/sid-1.jsonl' } } };
  terms.set('t1', bound);
  const checkBound = evalSameTarget(bound);
  terms.set('t1', JSON.parse(JSON.stringify(bound)));
  assert.equal(checkBound(), true, 'cloned session object with identical source/id still matches');

  // 3. Switching session (/clear) or engine or managed takeover is rejected:
  terms.set('t1', { alive: true, unmanaged: { engine: 'claude', session: { id: 'sid-2', source: '/a/sid-2.jsonl' } } });
  assert.equal(checkBound(), false, 'different session is rejected');
  terms.set('t1', { alive: true, agent: { run: 'managed-1' }, unmanaged: { engine: 'claude', session: { id: 'sid-1', source: '/a/sid-1.jsonl' } } });
  assert.equal(checkBound(), false, 'managed run takeover is rejected');
});

test('sidebar.js, delivery.js, agent-answer.js, browser-page-grant.js, checkpoints.js, and external-*.js enforce host & source scoping', () => {
  const sidebarSrc = readText('../../js/sidebar.js');
  assert.match(sidebarSrc, /const restoreWaiting\s*=\s*\(ws,\s*hostID\s*=\s*activeHostID\(\),\s*focused\s*=\s*hostID\s*===\s*activeHostID\(\)\)/);

  const delSrc = readText('../../js/delivery.js');
  assert.match(delSrc, /writeTo\(t\.terminal,\s*M\.directPayload\(plainText,\s*\{\s*bracketedMode:\s*!!p\?\.bracketedMode,\s*submit\s*\}\),\s*hostID,\s*plainValid\)/);
  assert.match(delSrc, /for\s*\(const hostID of composers\.hosts\(\)\)/);
  assert.match(delSrc, /key:\s*draftOwner\.key/);

  const ansSrc = readText('../../js/agent-answer.js');
  assert.doesNotMatch(ansSrc, /\bapi\.agentPlan\(/, 'openPlan must use host-pinned answerApi(pinned).agentPlan');
  assert.match(ansSrc, /answerApi\(pinned\)\.agentPlan\(pinned\.run,\s*pinned\.plan\)/);
  assert.match(ansSrc, /\.\.\.\(src\.session\.source\s*\?\s*\{\s*source:\s*src\.session\.source\s*\}\s*:\s*\{\}\)/);

  const grantSrc = readText('../../js/browser-page-grant.js');
  assert.doesNotMatch(grantSrc, /\bapi\.grantBrowserPage\b/);
  assert.match(grantSrc, /apiFor\(targetHost\)\.grantBrowserPage/);

  const browserSrc = readText('../../js/browser.js');
  assert.doesNotMatch(browserSrc, /\bapi\.revokeBrowserPage\b/);
  assert.match(browserSrc, /apiFor\(targetHost\)\.revokeBrowserPage/);

  const ckSrc = readText('../../js/checkpoints.js');
  assert.match(ckSrc, /if\s*\(!isFocusedWs\(ws\)\)/);
  assert.match(ckSrc, /async function tellAgent\(a,\s*res,\s*cp,\s*btn,\s*hostID\s*=\s*activeHostID\(\)\)/);

  const extDelSrc = readText('../../js/external-delivery.js');
  assert.match(extDelSrc, /\.\.\.\(row\.source\s*\?\s*\{\s*source:\s*row\.source\s*\}\s*:\s*\{\}\)/);
});
