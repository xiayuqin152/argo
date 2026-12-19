// b_merge (A2 → B): the A2 behaviours that had to become per host when the
// one-window, many-host line was merged on top of them.
// node --test web/dev/test/*.test.mjs
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '../../js');
const read = (f) => fs.readFileSync(path.join(ROOT, f), 'utf8');
const A = 'aaaaaaaa-0000-4000-8000-000000000001';
const B = 'bbbbbbbb-0000-4000-8000-000000000002';

function shell() {
  const posts = [], listeners = new Map();
  globalThis.window = {
    loomNative: { hostID: A, links: {} },
    webkit: { messageHandlers: { loom: { postMessage: (m) => posts.push(JSON.parse(JSON.stringify(m))) } } },
    addEventListener: (ev, fn) => { if (!listeners.has(ev)) listeners.set(ev, []); listeners.get(ev).push(fn); },
    dispatch: (detail) => { for (const fn of listeners.get('loom:native') || []) fn({ detail }); },
  };
  return { posts, win: globalThis.window };
}

// T2 / D50 Q3: one history row per host; the request names that row's host.
test('settings has one 浏览历史 row per host and each clear names its host', async () => {
  const { posts } = shell();
  const { historyRowModels, clearBrowserHistory } = await import(`../../js/browser-history.js?${Date.now()}`);
  assert.deepEqual(historyRowModels([{ id: A, name: '本地' }]).map((m) => [m.hostID, m.label]), [[A, '浏览历史']]);
  const rows = historyRowModels([{ id: A, name: '本地' }, { id: B, name: 'SG' }]);
  assert.deepEqual(rows.map((m) => m.label), ['浏览历史 · 本地', '浏览历史 · SG']);
  assert.deepEqual(rows.map((m) => m.hostID), [A, B], 'each row clears its own host');
  assert.match(rows[1].button, /「SG」/);
  clearBrowserHistory(B);
  assert.deepEqual(posts.at(-1), { type: 'browser', op: 'browserHistory', hostID: B, action: 'clear' });
});

// The clear answer is shown for any host, before the on-screen host filter.
test('a browserHistory clear answer is handled before the host/workspace filter', () => {
  const src = read('browser.js');
  const at = src.indexOf('export function onNativeBrowser(ev)');
  const body = src.slice(at, at + 1600);
  const ack = body.indexOf("ev.type === 'browserHistory' && typeof ev.cleared === 'boolean'");
  const filter = body.indexOf('if (ev.hostID !== (workspaceHost || activeHostID())) return false;');
  assert.ok(ack > 0 && filter > 0 && ack < filter, 'the answer must not depend on the host on screen');
});

test('legacy version notices cannot offer to replace a remote runtime', async () => {
  const { win } = shell();
  win.loomNative.links = { [B]: { mismatch: 'old', mismatchDowngrade: true, connection: 'live' } };
  const link = await import(`../../js/link.js?${Date.now()}`);
  link.initLink();
  win.dispatch({ type: 'loomdMismatch', hostID: A, short: 'old', downgrade: true });
  assert.equal(link.linkDetail(B).state, 'live');
  assert.equal('mismatch' in link.linkDetail(B), false);
  assert.equal('mismatch' in link.linkDetail(A), false);
});

// T3 / S3: the closed-terminal record is removed from the list of the host and
// workspace the reopen started on.
test('reopen takes the closed record out of the place it started on', () => {
  const src = read('terminals.js');
  assert.match(src, /function forgetClosed\(rec, ws = app\.wsId, hostID = activeHostID\(\)\)/);
  assert.match(src, /readClosed\(ws, hostID\)\.filter/);
  const at = src.indexOf('async function reopenClosed(rec)');
  const body = src.slice(at, src.indexOf('\n}\n', at));
  assert.equal((body.match(/forgetClosed\(rec, ws, focus\.hostID\)/g) || []).length, 2, body);
  assert.doesNotMatch(body, /app\.wsId !== ws|\bapi\./, 'every check and request is pinned to the focus');
});

// T6 / S9: requests that change a host and are sent after a wait or a
// confirmation go to the host the action began on, never to `api` (which
// follows whichever host is focused when the request is sent).
test('mutating requests after a wait are pinned to their host', () => {
  const banned = {
    'race.js': ['pickRace', 'startRace', 'race', 'shareRace', 'roles'],
    'worktrees.js': ['removeWorktree', 'removeSafeWorktrees', 'pruneWorktrees', 'worktrees', 'gitObjects'],
    'sessions.js': ['resumeSession', 'forkSession', 'restoreEndedRun', 'restoreEnded', 'sessions', 'searchSessionBodies'],
    'agentrail.js': ['agent'],
    'worktreesetup.js': ['worktreeSetupStatus', 'worktreeSetup', 'runWorktreeSetup', 'saveWorktreeSetup'],
    'background.js': ['attachBackground'],
    'board.js': ['taskBoard', 'taskPreflight', 'mergeTask'],
    'config-transfer.js': ['configExport', 'configPreview', 'configImport', 'health'],
    'commit-links.js': ['gitObjects'],
    'review.js': ['reviewLooseDelete', 'reviewLoose', 'reviewSent', 'reviewFetch', 'reviewDefaultBase', 'sendReviewNotes', 'confirmReviewSend'],
    'terminals.js': ['createTerminal', 'createAgent', 'resumeSession', 'deleteTerminal'],
    'fork.js': ['forkAgent', 'terminal'],
    'uievents.js': ['createTerminal'],
    // b_merge round 3 (next): task flow, gateway refusals/network proxy, digest,
    // session library and resume-all, Tracker task creation.
    'tasks.js': ['taskBase', 'createTask', 'addTaskRepo', 'taskChanges', 'deleteTask'],
    'network-settings.js': ['networkProxy', 'testNetworkProxy', 'setNetworkProxy', 'gatewayRefusals', 'unbanGateway'],
    'digest.js': ['digest', 'digestSettings', 'notifyTargets', 'updateDigestSettings', 'setDigestBranch', 'timezone'],
    // L1 (review_bmerge): dialogs and sections send to the host they were opened for.
    'checkpoints.js': ['createCheckpoint', 'checkpoints', 'updateCheckpointNote', 'compareCheckpoint', 'checkpointPlan', 'restoreCheckpoint', 'removeCheckpointPath', 'gcRepo'],
    'quickcommands.js': ['reorderQuickCommands', 'deleteQuickCommand', 'updateQuickCommand', 'createQuickCommand'],
    'scheduled.js': ['updateScheduledTask', 'runScheduledTask', 'deleteScheduledTask', 'createScheduledTask', 'scheduledTasks', 'listDemos', 'scheduledRuns', 'scheduledRun', 'continueTask'],
    'team.js': ['saveRoles', 'resetRoles', 'setLedgerItem', 'ledger', 'taskTranscript', 'editProfile'],
    'sidebar.js': ['addProjectRoot', 'updateProject', 'updateWorkspace', 'createWorkspace', 'deleteTerminal'],
    'notifyout.js': ['notifyTargets', 'notifyStatus', 'testNotifyTarget', 'notifyHistory', 'retryNotifyDelivery', 'restoreNotifyTarget', 'updateNotifyTargets', 'notifyPreview'],
    'resume-paste.js': ['resumeCheck', 'sessionHandoff', 'resumeSession'],
    'git-op-menu.js': ['enqueue', 'abortPlan', 'abortGit', 'restoreAbortBackup'],
    'keepfull.js': ['enqueue', 'taskCapacity', 'setTaskCapacity', 'setTaskLimits', 'hostResources'],
  };
  const bad = [];
  for (const [file, names] of Object.entries(banned)) {
    const src = read(file);
    for (const n of names) if (new RegExp(`(?<![.\\w])api\\.${n}\\(`).test(src)) bad.push(`${file}: api.${n}(`);
  }
  assert.deepEqual(bad, []);
  // loomd now owns queued launches; the request retains the initiating host.
  assert.match(read('terminals.js'), /apiFor\(focus\.hostID\)\.createAgent\(body\b/);
  assert.match(read('terminals.js'), /afterSetup: true/);
});

// The ＋ menu's Agent catalog is per host: one host's CLIs never paint another's
// menu (state.js is not importable under node, so the module is read).
test('the cached Agent catalog is kept per host', () => {
  const src = read('profiles-cache.js');
  assert.match(src, /export function cachedProfiles\(hostID = activeHostID\(\)\)/);
  assert.match(src, /memory\.get\(hostID\)/);
  assert.match(src, /storageSlot\(KEY, hostID\)/);
  assert.match(src, /apiFor\(hostID\)\.profiles\(\{ rescan \}\)/);
  assert.doesNotMatch(src, /app\.profiles\.length\) return app\.profiles/, 'the focused host\'s list is not every host\'s cache');
  const menu = read('terminals.js');
  assert.match(menu, /cachedProfiles\(menuHost\)/);
  assert.match(menu, /refreshProfiles\(menuHost\)/);
});

// b_merge round 3: the shell owns Agent notifications (D54). The page reports
// the visible runs of the host on screen (again at once on a host switch) and
// a terminal signal under the pane's own host.
test('visible runs follow the host on screen and terminal signals name their host', () => {
  const agents = read('agents.js');
  assert.match(agents, /bus\.on\('host', \(\) => \{ closeForeignInspector\(\); publishVisible\(true\); \}\);/);
  assert.match(agents, /agentNotice\('autoResumeStopped', a\.run, n\.key, a\.hostID \|\| activeHostID\(\)\)/);
  assert.match(read('terminals.js'), /terminalSignal\(\{ \.\.\.message, hostID: this\.hostID \}\)/);
});

// b_merge round 3: next's W1 background connects and output batch sit on the
// host-scoped pane tables. Output is matched by pane (keys repeat between
// hosts), and only the host on screen gets background streams.
test('background terminal connects stay on the host on screen', () => {
  const t = read('terminals.js');
  assert.match(t, /bgNoteOutput\(this\)/);
  assert.match(t, /bg\.shown = new Set\(shownPanes\(\)\)/);
  assert.match(t, /for \(const p of pool\.panes\.values\(\)\) if \(\(p\.hostID \|\| activeHostID\(\)\) === activeHostID\(\)\) add\(p\);/);
  const api = read('api.js');
  assert.match(api, /const readKey = `\$\{hostClient\.hostID\} \$\{method\} \$\{path\}\$\{conditional \? ` conditional:\$\{conditional\.etag \|\| ''\}` : ''\}`;/, 'host, method, path and conditional ETag partition the read');
  assert.match(api, /return idempotent && !signal \? dedupeRead\(readKey, run\) : run\(\);/, 'the same URL on two hosts is two reads');
});

// The ext-api host bridge passes an explicit host client rather than raw fetch.
test('ext-api requests always bind through host clients', () => {
  assert.doesNotMatch(read('ext-api.js'), /(?<![.\w])request\('(GET|POST|PUT|DELETE)'/, 'ext-api.js');
});

test('checkpoints removeFromAll uses dialog-bound hostApi and checkpointCounts is host-scoped', () => {
  const src = read('checkpoints.js');
  const rmStart = src.indexOf('async function removeFromAll(');
  const rmEnd = src.indexOf('\n// D73/FT16-04:', rmStart);
  assert.ok(rmStart > 0 && rmEnd > rmStart);
  const rmBody = src.slice(rmStart, rmEnd);
  assert.match(rmBody, /^async function removeFromAll\(hostApi, repo, rel\b/);
  assert.doesNotMatch(rmBody, /activeHostID\(\)/, 'removeFromAll must never re-read activeHostID()');
  assert.match(rmBody, /hostApi\.removeCheckpointPath\(/);
  assert.match(rmBody, /hostApi\.gcRepo\(/);
  assert.match(src, /const checkpointCounts = new HostScopedMap\(\);/);
});

