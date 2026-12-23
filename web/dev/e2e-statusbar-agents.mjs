#!/usr/bin/env node
// Compact status bar against two real, private loomd/ptyd pairs and
// Chromium. Real workspace/Agent APIs, hooks, event feeds and a hand-started
// fake Codex process; no injected app state or mocked Agent/terminal lists.
// node web/dev/e2e-statusbar-agents.mjs [--loomd <path>] [--shots <dir>]
import fs from 'node:fs';
import path from 'node:path';
import { execFileSync } from 'node:child_process';
import { createFixture } from './multihost-fixture.mjs';
import { fakeCLI, hookRelayShell, loomdBinary, sendAgentHookSync, shotsDir } from './e2e-args.mjs';

const binary = loomdBinary(process.argv.slice(2));
const out = shotsDir(process.argv.slice(2), '/tmp/loom-statusbar-agents');
const fixture = createFixture({ binary, out, prefix: 'loom-statusbar-agents-' });
const { checks, ok, wait, envFor, startHost, openRegister, command, call, project, launchBrowser, openPage, cleanup, token } = fixture;
const REMOTE = '22222222-2222-4222-8222-222222222222';
const SID = '01a191b3-fd10-7ea1-8ee9-e6ed6176c0de';
const J = JSON.stringify;
const errors = [];
const snapshots = [];
const diagnostics = [], seenRequests = [];
let diagnosticHosts = [];
let page, failure;
const ev = (source) => page.evaluate(source);
const item = `document.querySelector('#statusbar [data-key="agents"]')`;
const bar = () => ev(`document.querySelector('#statusbar')?.textContent || ''`);
const until = (source, label, ms) => wait(() => ev(source), label, ms);
const noAgentsItem = `${item} === null && !document.querySelector('#statusbar').textContent.includes('全项目')`;
const hostCards = `[...__loom.app.agentsByWs.values()].flat()`;
const untilWaiting = (n, label, extra = 'true') => until(`(async () => {
  const { isNeedsYou } = await import('/js/agentstate.js');
  const { unmanagedAgents } = await import('/js/manual-agents.js');
  const cards = ${hostCards};
  return [...cards, ...unmanagedAgents(__loom.sidebar.agentTerminals(), cards)].filter(isNeedsYou).length === ${n} && (${extra});
})()`, label);

function configure(host) {
  host.env.GOMAXPROCS = '2';
  host.cliBin = path.join(host.base, 'bin');
  const cli = path.join(host.cliBin, 'fixture-agent');
  fs.writeFileSync(cli, fakeCLI(binary, `#!/bin/sh
case "$1" in --version) echo '2.1.289 (Claude Code)'; exit;; agents) echo '[]'; exit;; esac
sid=''
while [ "$#" -gt 0 ]; do
  case "$1" in --session-id) sid="$2"; shift;; esac
  shift
done
printf '{"hook_event_name":"SessionStart","source":"startup","session_id":"%s"}' "$sid" | "$LOOMD" hook
${hookRelayShell(binary)}
: > "$XDG_STATE_HOME/loom/sessions/$LOOM_RUN_ID/fixture-ready"
echo 'private managed Agent ready'
while IFS= read -r line; do :; done
`), { mode: 0o700 });
  const config = path.join(host.config, 'config.json');
  fs.writeFileSync(config, J({ ...JSON.parse(fs.readFileSync(config, 'utf8')), profiles: [{ name: 'Fixture Agent', engine: 'claude', command: cli }] }), { mode: 0o600 });
  fs.writeFileSync(path.join(host.base, 'bin', 'codex'), `#!/bin/sh
exec 3>>"$HOME/.codex/sessions/fixture/rollout-${SID}.jsonl"
echo 'private manual Codex ready'
while IFS= read -r line; do
  case "$line" in notify) printf '\\a';; quit) exit;; esac
done
`, { mode: 0o700 });
}

function hook(host, term, name, extra = {}) {
  const manifest = JSON.parse(fs.readFileSync(path.join(host.env.XDG_STATE_HOME, 'loom/sessions', term.agent.run, 'manifest.json'), 'utf8'));
  const res = sendAgentHookSync(host.env.XDG_STATE_HOME, term.agent.run, { hook_event_name: name, session_id: manifest.root_session_id, ...extra }, 10000);
  if (res.status !== 0) throw new Error(`hook ${name} failed: ${res.stderr}`);
}

async function screenshot(name) {
  const shot = await page.send('Page.captureScreenshot', { format: 'png' });
  fs.writeFileSync(path.join(out, name + '.png'), Buffer.from(shot.data, 'base64'));
  snapshots.push({ name, bar: await bar(), agentsEntryPresent: await ev(`!!${item}`), host: await ev('__loom.activeHostID()'), ws: await ev('__loom.app.wsId') });
}

async function diagnose(name) {
  const hosts = await Promise.all(diagnosticHosts.map(async ({ host, terms }) => ({
    host: host.name,
    cards: (await call(host, 'GET', '/api/agents')).map(({ run, ws, state, stateText, stateStartedAt, unread, attention }) => ({ run, ws, state, stateText, stateStartedAt, unread, attention })),
    runs: terms.map((t) => {
      const dir = path.join(host.env.XDG_STATE_HOME, 'loom/sessions', t.agent.run);
      const events = fs.readFileSync(path.join(dir, 'events.jsonl'), 'utf8').trim().split('\n').filter(Boolean).map(JSON.parse);
      const marks = path.join(dir, 'attention.json');
      return { run: t.agent.run, events: events.map(({ received, hook_event_name }) => ({ received, hook_event_name })), marks: fs.existsSync(marks) ? JSON.parse(fs.readFileSync(marks, 'utf8')) : null };
    }),
  })));
  const ui = page ? await ev(`({ ws: __loom.app.wsId, terminalState: __loom.term.workspaceStatus(),
    activePane: document.activeElement?.closest('.pane')?.dataset.pane || '',
    visiblePanes: [...document.querySelectorAll('.pane')].filter((n) => n.checkVisibility()).map((n) => ({ pane: n.dataset.pane, terminal: n.dataset.term })) })`) : null;
  diagnostics.push({ name, at: new Date().toISOString(), hosts, ui, seenRequests: [...seenRequests] });
}

try {
  const local = envFor('local'), remote = envFor('remote');
  local.token = token('a'); remote.token = token('b');
  configure(local); configure(remote);
  await startHost(local, { local: true });
  await startHost(remote, { local: false });
  const alpha = await project(local, 'Alpha', path.join(local.work, 'alpha'));
  const beta = await project(local, 'Beta', path.join(local.work, 'beta'));
  const manualWs = await call(local, 'POST', '/api/workspaces', { projectId: alpha.project.id, name: 'Alpha CLI' });
  const emptyWs = await call(local, 'POST', '/api/workspaces', { projectId: beta.project.id, name: 'Beta Empty' });
  const remoteProject = await project(remote, 'Remote', path.join(remote.work, 'remote'));
  const launch = (host, ws, cwd) => call(host, 'POST', '/api/agents', { ws, cwd, context: 'root:' + cwd, profile: 'Fixture Agent' });
  const a = await launch(local, alpha.workspace.id, path.join(local.work, 'alpha'));
  const b = await launch(local, beta.workspace.id, path.join(local.work, 'beta'));
  const r = await launch(remote, remoteProject.workspace.id, path.join(remote.work, 'remote'));
  diagnosticHosts = [{ host: local, terms: [a, b] }, { host: remote, terms: [r] }];
  for (const [host, term] of [[local, a], [local, b], [remote, r]]) {
    await wait(() => fs.existsSync(path.join(host.env.XDG_STATE_HOME, 'loom/sessions', term.agent.run, 'fixture-ready')), 'managed CLI SessionStart completed');
    // The chat composer needs a proven native conversation as well as hooks.
    const manifest = JSON.parse(fs.readFileSync(path.join(host.env.XDG_STATE_HOME, 'loom/sessions', term.agent.run, 'manifest.json'), 'utf8'));
    const native = path.join(host.env.HOME, '.claude/projects', term.cwd.replace(/[^A-Za-z0-9]/g, '-'));
    fs.mkdirSync(native, { recursive: true });
    fs.writeFileSync(path.join(native, manifest.root_session_id + '.jsonl'), [
      { type: 'user', uuid: 'fixture-user', sessionId: manifest.root_session_id, cwd: term.cwd, timestamp: new Date().toISOString(), message: { role: 'user', content: 'Private fixture conversation' } },
      { type: 'assistant', uuid: 'fixture-assistant', sessionId: manifest.root_session_id, cwd: term.cwd, timestamp: new Date().toISOString(), message: { role: 'assistant', content: [{ type: 'text', text: 'Private fixture ready' }] } },
    ].map(J).join('\n') + '\n');
  }

  const nativeDir = path.join(local.env.HOME, '.codex/sessions/fixture');
  fs.mkdirSync(nativeDir, { recursive: true });
  fs.writeFileSync(path.join(nativeDir, `rollout-${SID}.jsonl`), [
    { type: 'session_meta', payload: { id: SID, cwd: path.join(local.work, 'alpha') } },
    { type: 'event_msg', timestamp: new Date().toISOString(), payload: { type: 'task_started', turn_id: 'fixture-turn' } },
  ].map(J).join('\n') + '\n');
  const manual = await call(local, 'POST', '/api/terminals', {
    ws: manualWs.id, cwd: path.join(local.work, 'alpha'), context: 'root:' + path.join(local.work, 'alpha'),
    command: ['/bin/bash', '--noprofile', '--norc', '-i'], cols: 100, rows: 30,
  });
  await call(local, 'POST', `/api/terminals/${manual.id}/input`, { data: path.join(local.cliBin, 'codex') + '\n' });
  await wait(async () => (await call(local, 'GET', '/api/terminals')).find((t) => t.id === manual.id)?.unmanaged?.state === 'working', 'real manual CLI observed');
  const reg = await openRegister(local);
  await command(reg, { op: 'register', hostID: '11111111-1111-4111-8111-111111111111', name: 'Local A', kind: 'local', endpoint: `127.0.0.1:${local.port}`, bearer: local.token });
  await command(reg, { op: 'register', hostID: REMOTE, name: 'Remote B', kind: 'remote', endpoint: `127.0.0.1:${remote.port}`, bearer: remote.token });

  const chrome = await launchBrowser();
  page = await openPage(chrome);
  page.on('Runtime.exceptionThrown', ({ exceptionDetails: d }) => errors.push(d.exception?.description || d.text));
  page.on('Network.requestWillBeSent', ({ request }) => {
    const pathname = new URL(request.url).pathname;
    if (request.method === 'POST' && /\/agents\/[^/]+\/seen$/.test(pathname)) seenRequests.push({ pathname, at: new Date().toISOString() });
  });
  await page.send('Runtime.enable');
  await page.send('Network.enable');
  await page.send('Page.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 800, deviceScaleFactor: 1, mobile: false });
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `localStorage.setItem('loom.lastWs', ${J(J(emptyWs.id))});` });
  await page.send('Page.navigate', { url: `${local.base}/?t=${local.token}` });
  await until(`document.documentElement.dataset.ready === '1'`, 'page ready');
  await ev(`__loom.switchWorkspace(${J(emptyWs.id)})`);
  await until(`__loom.app.wsId === ${J(emptyWs.id)} && __loom.term.workspaceStatus() === 'ready' && ![...document.querySelectorAll('.pane[data-term]')].some((n) => n.checkVisibility())`, 'empty workspace ready without a visible terminal');
  await diagnose('empty-workspace-before-turn');
  for (const [host, term] of [[local, a], [local, b], [remote, r]]) hook(host, term, 'UserPromptSubmit', { prompt: 'private fixture turn' });
  // The derived state tracker must observe the turn start before its end.
  // Sending start+Stop within one poll tick leaves an already-idle card idle.
  await wait(async () => {
    const [localCards, remoteCards] = await Promise.all([call(local, 'GET', '/api/agents'), call(remote, 'GET', '/api/agents')]);
    return [a, b].every((t) => localCards.find((c) => c.run === t.agent.run)?.state === 'working')
      && remoteCards.find((c) => c.run === r.agent.run)?.state === 'working';
  }, 'all managed turns observed working');
  await until(`${hostCards}.filter((a) => a.state === 'working').length === 2`, 'current-host managed turns reach page cache');
  await diagnose('managed-turns-observed-working');
  hook(local, b, 'Stop', { last_assistant_message: 'Finished the fixture.' });
  hook(remote, r, 'PermissionRequest', { tool_name: 'Bash', tool_input: { command: 'printf fixture' } });
  fs.appendFileSync(path.join(nativeDir, `rollout-${SID}.jsonl`), J({ type: 'event_msg', timestamp: new Date().toISOString(), payload: { type: 'task_started', turn_id: 'page-turn' } }) + '\n');
  await diagnose('initial-turns-sent');
  await until(`${hostCards}.find((a) => a.run === ${J(b.agent.run)})?.state === 'done' && ${noAgentsItem}`, 'compact bar with managed and manual Agents in other projects');
  ok(await ev(`__loom.app.agents.size === 0 && __loom.app.projects.length === 2 && __loom.app.workspaces.length === 4`), 'empty current workspace retains Agents from two projects and three other workspaces');
  await until(`document.getElementById('sb-live')?.textContent.includes('完成')`, 'background Agent completion is still announced');
  await screenshot('compact-empty-workspace');
  await ev(`__loom.switchWorkspace(${J(alpha.workspace.id)})`);
  await until(`__loom.app.wsId === ${J(alpha.workspace.id)}`, 'workspace switch');
  ok(await ev(noAgentsItem), 'switching workspace does not restore the removed all-project entry');
  await ev(`__loom.switchWorkspace(${J(emptyWs.id)})`);
  await until(`__loom.app.wsId === ${J(emptyWs.id)}`, 'return to empty workspace');

  hook(local, b, 'UserPromptSubmit', { prompt: 'another project update' });
  hook(local, b, 'PermissionRequest', { tool_name: 'Bash', tool_input: { command: 'printf other-project' } });
  await untilWaiting(1, 'background workspace question reaches the shared cache');
  await until(`document.getElementById('sb-live')?.textContent.includes('等你批准')`, 'background Agent permission request is still announced');
  ok(await ev(`__loom.app.wsId === ${J(emptyWs.id)} && ${noAgentsItem}`), 'background question preserves selected workspace and compact bar');

  // The sidebar remains the regular overview entry after removing the bar's summary.
  await ev(`document.querySelector('#sidebar .sb-more').click()`);
  await ev(`[...document.querySelectorAll('.menu [role="menuitem"]')].find(n => n.textContent.trim() === '总览').click()`);
  await until(`!document.querySelector('#overview').hidden && document.querySelectorAll('#overview .ov-card').length === 3`, 'sidebar opens overview with three deduplicated current-host cards');
  await screenshot('sidebar-overview');
  await ev(`document.querySelector('#overview [aria-label="关闭总览"]').click()`);

  await call(local, 'POST', `/api/terminals/${manual.id}/input`, { data: 'notify\n' });
  await untilWaiting(2, 'manual CLI observed waiting state');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 720, height: 700, deviceScaleFactor: 1, mobile: false });
  ok(await ev(noAgentsItem), 'all-project summary remains absent at 720px');
  await screenshot('compact-720');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 800, deviceScaleFactor: 1, mobile: false });

  hook(local, a, 'Stop', { last_assistant_message: 'Alpha complete.' });
  hook(local, b, 'Stop', { last_assistant_message: 'Beta complete.' });
  await until(`${hostCards}.filter((a) => a.state === 'done').length === 2`, 'two cross-project completions reach the shared cache');
  await ev(`__loom.focusHost(${J(REMOTE)})`);
  await until(`__loom.activeHostID() === ${J(REMOTE)} && ${hostCards}.length === 1 && ${hostCards}[0].run === ${J(r.agent.run)}`, 'host move isolates remote Agent cache');
  ok(await ev(noAgentsItem), 'host switch keeps the all-project entry absent');
  await screenshot('remote-isolated');
  await ev(`__loom.focusHost('self', { ws: ${J(emptyWs.id)} })`);
  await until(`__loom.activeHostID() === 'self' && ${hostCards}.length === 2`, 'return to original host');

  const ask = (id) => hook(local, b, 'PreToolUse', { tool_use_id: id, tool_name: 'AskUserQuestion', tool_input: {
    questions: [{ question: 'Continue the private fixture?', options: [{ label: 'Continue' }, { label: 'Pause' }] }],
  } });
  ask('ack-q1');
  await untilWaiting(2, 'managed and manual questions both remind');
  // Delay an actual pre-seen response without changing its payload. Leaving
  // the terminal before releasing it prevents visible-pane auto-seen from
  // hiding a resurrection in the all-project cache.
  await ev(`(() => { const real = window.fetch.bind(window); const target = ${J(beta.workspace.id)}; let hold = true;
    window.fetch = async (u, o) => {
      const url = new URL(u, location.href);
      if (hold && url.pathname.endsWith('/api/agents') && url.searchParams.get('ws') === target && o?.method === 'GET') {
        hold = false;
        const headers = new Headers(o.headers);
        headers.delete('If-None-Match');
        const response = await real(u, { ...o, headers });
        const text = await response.text();
        window.__lateWaitingPayload = JSON.parse(text);
        await new Promise((resolve) => { window.__releaseLateWaiting = resolve; });
        return new Response(text, { status: response.status, headers: response.headers });
      }
      return real(u, o);
    };
    window.__lateWaitingRead = __loom.agents.refreshWs(${J(beta.workspace.id)}); })()`);
  await until(`typeof __releaseLateWaiting === 'function' && __lateWaitingPayload.some((a) => a.run === ${J(b.agent.run)} && a.unread && a.waitingIDs.length)`, 'real pre-seen cross-project Agent response held');
  await ev(`__loom.switchWorkspace(${J(beta.workspace.id)})`);
  await until(`!!__loom.term.paneOf(${J(b.id)})`, 'managed pane ready');
  await ev(`__loom.term.focusTerminal(${J(b.id)})`);
  await untilWaiting(1, 'managed viewed question clears shared reminder and sidebar', `!document.querySelector('.ws-row[data-ws="${beta.workspace.id}"] .needs-you')`);
  const viewed = (await call(local, 'GET', '/api/agents')).find((c) => c.run === b.agent.run);
  ok(viewed.state === 'waiting' && !viewed.unread && viewed.ask?.text === 'Continue the private fixture?', 'view acknowledgement retains managed question and true waiting state');
  await ev(`__loom.switchWorkspace(${J(emptyWs.id)})`);
  await ev(`__releaseLateWaiting(); __lateWaitingRead`);
  ok(await ev(`__loom.app.agentsByWs.get(${J(beta.workspace.id)}).find((a) => a.run === ${J(b.agent.run)}).unread === false`), 'late pre-seen Agent response cannot resurrect the viewed question after leaving its project');
  await untilWaiting(1, 'shared cache and sidebar retain the read marker after the stale response', `!document.querySelector('.ws-row[data-ws="${beta.workspace.id}"] .needs-you')`);
  ask('ack-q2');
  await untilWaiting(2, 'new same-text question rearms');
  const freshQuestion = (await call(local, 'GET', '/api/attention')).waiting.find((q) => q.run === b.agent.run);
  await call(local, 'POST', `/api/agents/${b.agent.run}/seen`, { waitingIDs: [viewed.ask.questionID] });
  ok((await call(local, 'GET', '/api/agents')).find((c) => c.run === b.agent.run).unread, 'late exact seen request does not consume a replacement question');
  await call(local, 'POST', `/api/agents/${b.agent.run}/reply`, { terminal: b.id, agent: freshQuestion.agent, questionID: freshQuestion.questionID, text: 'Continue' });
  await untilWaiting(1, 'successful exact reply updates shared reminders');
  ok((await call(local, 'GET', '/api/attention')).waiting.some((q) => q.run === b.agent.run && q.questionID === freshQuestion.questionID && q.unread === false), 'successful reply acknowledges only its exact question while retaining native question data');

  await ev(`__loom.switchWorkspace(${J(manualWs.id)})`);
  await until(`!!__loom.term.paneOf(${J(manual.id)})`, 'manual pane ready');
  await ev(`__loom.term.focusTerminal(${J(manual.id)})`);
  await untilWaiting(0, 'manual view clears shared reminder and sidebar', `!document.querySelector('.ws-row[data-ws="${manualWs.id}"] .needs-you')`);
  const manualSeen = (await call(local, 'GET', '/api/attention')).waiting.find((q) => q.terminal === manual.id);
  ok(manualSeen?.unread === false && manualSeen.terminalOnly, 'manual CLI stays waiting with terminal-only answer guard after viewing');
  await ev(`__loom.switchWorkspace(${J(emptyWs.id)})`);
  await call(local, 'POST', `/api/terminals/${manual.id}/input`, { data: 'notify\n' });
  await untilWaiting(1, 'new manual question rearms after leaving');
  await call(local, 'POST', `/api/terminals/${manual.id}/seen`, { waitingIDs: [manualSeen.questionID] });
  ok((await call(local, 'GET', `/api/terminals/${manual.id}`)).unmanaged.unread, 'old manual question identity cannot consume a new signal');
  await ev(`__loom.switchWorkspace(${J(manualWs.id)})`);
  await until(`!!__loom.term.paneOf(${J(manual.id)})`, 'manual pane restored');
  await ev(`__loom.term.focusTerminal(${J(manual.id)})`);
  await untilWaiting(0, 'manual second view clears the new reminder');

  await ev(`__loom.switchWorkspace(${J(emptyWs.id)})`);
  ask('ack-chat-q3');
  await untilWaiting(1, 'chat question reminds in background');
  await ev(`__loom.switchWorkspace(${J(beta.workspace.id)})`);
  await until(`!!__loom.term.paneOf(${J(b.id)})`, 'chat target restored');
  await ev(`__loom.term.paneOf(${J(b.id)}).chat.setActive(true, true)`);
  await untilWaiting(0, 'entering chat acknowledges without hiding the question', `!!document.querySelector('.pane[data-term="${b.id}"] .chat-question')`);
  await until(`(() => {
    const chat = __loom.term.paneOf(${J(b.id)}).chat;
    return chat.identity && !chat.loading && !chat.input.disabled && chat.input.offsetHeight;
  })()`, 'chat has bound the transcript and enabled input before queuing');
  // Enter answers the current question. Mod+Enter explicitly queues a follow-up.
  await ev(`(async () => {
    const { isMac } = await import('/js/util.js');
    const input = document.querySelector('.pane[data-term="${b.id}"] .chat-input');
    input.focus();
    input.value = 'A later queued message';
    input.dispatchEvent(new Event('input', { bubbles:true }));
    input.dispatchEvent(new KeyboardEvent('keydown', {key:'Enter', metaKey:isMac, ctrlKey:!isMac, bubbles:true, cancelable:true}));
  })()`);
  await until(`document.querySelector('.pane[data-term="${b.id}"] .chat-queue:not([hidden]) .chat-queue-text')?.textContent === 'A later queued message'`, 'ordinary chat message remains queued behind question');
  const chatWaiting = (await call(local, 'GET', '/api/agents')).find((c) => c.run === b.agent.run);
  ok(chatWaiting.state === 'waiting' && !chatWaiting.unread && chatWaiting.ask?.text === 'Continue the private fixture?', 'typing and sending reads the question without answering or clearing its native guard');
  await screenshot('waiting-acknowledged');
  await ev(`__loom.switchWorkspace(${J(emptyWs.id)})`);

  await call(local, 'POST', `/api/terminals/${manual.id}/input`, { data: 'quit\n' });
  await until(`(async () => { const { unmanagedAgents } = await import('/js/manual-agents.js'); return unmanagedAgents(__loom.sidebar.agentTerminals(), ${hostCards}).length === 0; })()`, 'manual CLI ended and observed terminal cache refreshed');
  ok(await ev(`${hostCards}.length === 2 && ${noAgentsItem}`), 'two managed cards remain without restoring the removed entry');
  await ev(`__loom.focusHost(${J(REMOTE)})`);
  await untilWaiting(1, 'remote restored', `__loom.activeHostID() === ${J(REMOTE)}`);
  await command(reg, { op: 'offline', hostID: REMOTE });
  await ev(`__loom.hosts.refresh()`);
  await until(`__loom.hosts.views().find((v) => v.id === ${J(REMOTE)})?.state === 'offline' && document.querySelector('#statusbar').innerText.includes('连接中断')`, 'router shows the offline host');
  ok(!await ev(`!!document.querySelector('#statusbar [data-key="reconnect"]')`), 'plain browsers do not offer native-only recovery');
  await ev(`window.dispatchEvent(new CustomEvent('loom:native', { detail: {
    type:'hosts', hosts:__loom.hosts.views().map(({id,name,kind,state}) => ({id,name,kind,state}))
  } }))`);
  await until(`document.querySelector('#statusbar [data-key="reconnect"]')?.innerText.includes('重连')`, 'offline host retains its connection recovery action in the native shell');
  ok(await ev(noAgentsItem), 'offline host keeps the all-project entry absent');
  await screenshot('remote-offline');
  ok(errors.length === 0, 'no uncaught page errors');
  console.log('STATUSBAR_AGENTS_OK');
} catch (error) {
  failure = error;
  await diagnose('failure').catch((e) => diagnostics.push({ name: 'diagnostic-error', error: e.message }));
  if (page) await screenshot('failure').catch(() => {});
  throw error;
} finally {
  fs.writeFileSync(path.join(out, 'result.json'), J({ checks, snapshots, diagnostics, seenRequests, errors, failure: failure?.stack || null }));
  await cleanup();
}
