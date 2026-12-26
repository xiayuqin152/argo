import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm, { SourceTextModule, SyntheticModule } from 'node:vm';
import { createDOM } from './support/overlay-dom.mjs';

const readJS = (file) => fs.readFileSync(new URL(`../../js/${file}`, import.meta.url), 'utf8');
const readCSS = (file) => fs.readFileSync(new URL(`../../css/${file}`, import.meta.url), 'utf8');
const noop = () => {};

function makeH(document) {
  return function h(spec, ...args) {
    const [head, ...classes] = spec.split('.');
    const [tag, id] = head.split('#');
    const el = document.createElement(tag || 'div');
    if (id) el.id = id;
    if (classes.length) el.className = classes.join(' ');
    for (const arg of args) {
      if (arg === null || arg === undefined || arg === false) continue;
      if (typeof arg === 'string') el.append(arg);
      else if (Array.isArray(arg)) { for (const c of arg) if (c) el.append(c); }
      else if (arg?.nodeType) el.append(arg);
      else if (typeof arg === 'object') {
        for (const [k, v] of Object.entries(arg)) {
          if (v === undefined || v === null) continue;
          if (k === 'hidden') el.hidden = !!v;
          else if (k === 'disabled') el.disabled = !!v;
          else if (k === 'dataset') Object.assign(el.dataset, v);
          else if (k.startsWith('on') && typeof v === 'function') el.addEventListener(k.slice(2), v);
          else el.setAttribute(k, String(v));
        }
      }
    }
    return el;
  };
}

test('Specs #1 & #2: AgentChat.canRender/visiblePane support cross-host floating panes and chat-changes recovers after retireEvents', async () => {
  const chatSrc = readJS('agent-chat.js');
  const termsSrc = readJS('terminals.js');
  const eventsSrc = readJS('events.js');
  const changesSrc = readJS('chat-changes.js');

  assert.match(termsSrc, /export function visiblePane\(key,\s*targetHostID\s*=\s*activeHostID\(\)\)/);
  assert.match(termsSrc, /if\s*\(targetHostID\s*!==\s*hostID\)\s*return\s*false;/);
  assert.match(termsSrc, /const syncLiveChatFeeds = \(\) => queueMicrotask\(\(\) => \{\s*for \(const p of viewPanes\(\)\) if \(p\.chat\?\.canPoll\?\.\(\)\) p\.chat\.syncChatFeed\?\.\(p\.chat\);\s*\}\);/);
  assert.match(termsSrc, /bus\.on\('caps',\s*syncLiveChatFeeds\);/);
  assert.match(chatSrc, /this\.renderQuestion\(\);\s*this\.renderBackgroundStatus\?\.\(this\.currentCard\(\)\);\s*this\.renderApprovals\(\);\s*this\.syncQueue\(\);/);
  assert.match(chatSrc, /this\.p\.floating\s*\?\s*visiblePane\(this\.p\.key,\s*this\.p\.hostID\)/);
  assert.match(eventsSrc, /feed\.retired\s*=\s*true;\s*stop\(feed\);/);
  assert.match(changesSrc, /!host\.feed\?\.retired/);

  // Runtime verification: retiring a feed marks feed.retired = true, and syncChatFeed re-subscribes!
  const opened = [];
  const context = vm.createContext({ queueMicrotask, Map, Set, Array });
  const synth = (id, obj) => new SyntheticModule(Object.keys(obj), function () {
    for (const [k, v] of Object.entries(obj)) this.setExport(k, v);
  }, { context, identifier: id });
  const stubs = {
    './caps.js': { CAP: { chatChanges: 'chat.changes' }, hasCap: () => true },
    './host-client.js': { activeHostID: () => 'host-a', clientFor: (h) => ({ hostID: h }), hostDirectory: () => new Map([['host-a', { capabilities: ['chat.changes'] }]]) },
    './events.js': {
      subscribeFeed(_src, _ws, params, handlers) {
        const feed = { ...handlers, params, retired: false };
        opened.push(feed);
        return feed;
      },
      unsubscribeFeed: noop,
    },
  };
  const mod = new SourceTextModule(changesSrc, { context, identifier: 'chat-changes.js' });
  await mod.link((spec) => synth(spec, stubs[spec]));
  await mod.evaluate();

  const chat = {
    p: { hostID: 'host-a', ws: 'ws-1', id: 't1' },
    mode: 'latest', identity: { session: 's1' }, source: 'file', freshTranscript: false, transcriptSize: 100,
    canPoll: () => true, isDead: () => false, transcriptChanged: noop,
  };
  mod.namespace.syncChatFeed(chat);
  await Promise.resolve();
  assert.equal(opened.length, 1);

  // Simulate retireEvents(host-a) retiring the feed while floating pane remains visible:
  opened[0].retired = true;
  mod.namespace.syncChatFeed(chat);
  await Promise.resolve();
  assert.equal(opened.length, 2, 'syncChatFeed must re-subscribe after feed.retired = true');
});

test('Specs #3 & #4: delivery.js pins discuss readonly storage to pane.hostID and worksummary.js pins redact to owning host with focus guards', async () => {
  const stateSrc = readJS('state.js');
  const delSrc = readJS('delivery.js');
  assert.match(stateSrc, /export function hostIdentity\(hostID\s*=\s*activeHostID\(\)\)/);
  assert.match(delSrc, /function discussNow\(hostID\)/);
  assert.match(delSrc, /checked:\s*discussOn\(run,\s*hostID\),\s*onchange:\s*\(\)\s*=>\s*setDiscussOn\(run,\s*discussBox\.checked,\s*hostID\)/);
  assert.match(delSrc, /readonly:\s*discussOn\(run,\s*hostID\)/);

  // Runtime test of worksummary.js across host switch:
  const dom = createDOM();
  const h = makeH(dom.document);
  let activeHost = 'host-a';
  let activeWs = 'ws-1';
  let resolveAgent = null;
  const redactCalls = [];
  let modals = 0;

  const ctx = vm.createContext({ setTimeout, clearTimeout, navigator: { clipboard: { writeText: async () => {} } }, Promise, Object, String });
  const synth = (id, obj) => new SyntheticModule(Object.keys(obj), function () {
    for (const [k, v] of Object.entries(obj)) this.setExport(k, v);
  }, { context: ctx, identifier: id });
  const wsStubs = {
    './util.js': { h },
    './api.js': {
      apiFor: (host) => ({
        agent: () => new Promise((r) => { resolveAgent = r; }),
        redact: async (text) => { redactCalls.push({ host, text }); return { text, masked: true }; },
      }),
    },
    './state.js': {
      focusRef: () => ({ hostID: activeHost, wsID: activeWs }),
      stillFocused: (ref) => ref.hostID === activeHost && ref.wsID === activeWs,
    },
    './ui.js': { modal: async () => { modals++; }, toast: noop },
    './clipboard.js': { writeClipboard: async () => {} },
    './worksummary-model.js': await import('../../js/worksummary-model.js'),
    './session-markdown.js': { renderMarkdown: () => null },
  };
  const wsMod = new SourceTextModule(readJS('worksummary.js'), { context: ctx, identifier: 'worksummary.js' });
  await wsMod.link((spec) => synth(spec, wsStubs[spec]));
  await wsMod.evaluate();

  const pane = { hostID: 'host-a', disposed: false, agent: { run: 'run-1', title: 'Task' } };
  const p = wsMod.namespace.openWorkSummary(pane);
  // Switch to host-b while GET /api/agents/run-1 is in flight:
  activeHost = 'host-b';
  pane.disposed = true;
  resolveAgent({ title: 'Task', userTurns: [{ text: 'SECRET_PROMPT' }] });
  await p;
  assert.equal(redactCalls.length, 0, 'must NEVER send Host A unredacted text to Host B /api/redact');
  assert.equal(modals, 0, 'must NOT open stale summary modal after host switch');
});

test('Specs #5, #6, #7: patrol/compact-now/agentrail forward hostID, claimResume/heal pin hostID, and tabsearch yields z-index below .backdrop', async () => {
  assert.match(readJS('patrol.js'), /deliver\(\{\s*terminal:\s*pane\.id,\s*run,\s*hostID/);
  assert.match(readJS('compact-now.js'), /deliver\(\{\s*terminal:\s*pane\.id,\s*run:\s*pane\.agent\.run,\s*hostID/);
  assert.match(readJS('agentrail.js'), /m\.draftInsert\(this\.pane\.id,\s*text,\s*this\.pane\.hostID\)/);
  assert.match(readJS('resume-claim.js'), /apiFor\(hostID\)\.resume\(a\.run/);
  assert.match(readJS('heal.js'), /if\s*\(activeHostID\(\)\s*!==\s*hostID\)\s*return\s*false;/);
  assert.match(readCSS('app.css'), /\.tbs:has\(~\s*\.backdrop\)[^{]*\{\s*z-index:\s*850;\s*\}/);
  assert.match(readJS('tabsearch.js'), /ul\.addEventListener\('click',\s*\(e\)\s*=>\s*\{\s*if\s*\(!dialog\.isTop\(\)\s*\|\|\s*menuOpen\(\)\)\s*return;/);
});

test('Specs #8, #9, #10, #11: agent-conclusions, path-menu/main, restore, and lead-prompt enforce host/workspace isolation', () => {
  const ccSrc = readJS('agent-conclusions.js');
  const agentsSrc = readJS('agents.js');
  const pmSrc = readJS('path-menu.js');
  const mainSrc = readJS('main.js');
  const restoreSrc = readJS('restore.js');
  const lpSrc = readJS('lead-prompt.js');

  assert.doesNotMatch(ccSrc, /import\s*\{\s*api\s*\}/);
  assert.match(ccSrc, /putBack\(run,\s*c,\s*hostID\)/);
  assert.match(agentsSrc, /export function patchSessionDetail\(run,\s*patch,\s*hostID\s*=\s*null\)/);

  assert.match(pmSrc, /bus\.emit\('open-here',\s*\{\s*hostID:\s*file\.hostID\s*\|\|\s*activeHostID\(\),\s*ws:\s*file\.ws\s*\|\|\s*app\.wsId/);
  assert.match(mainSrc, /bus\.emit\('open-in-workspace',\s*\{\s*hostID:\s*targetHost,\s*ws:\s*targetWs,\s*ctx:\s*fallbackCtx,\s*then:\s*launch\s*\}\)/);

  assert.match(restoreSrc, /export async function pickEndedRuns\(ws,\s*hostApi\s*=\s*apiFor\(activeHostID\(\)\),\s*onRead\s*=\s*\(\)\s*=>\s*\{\},\s*\{\s*isCurrent\s*\}\s*=\s*\{\}\)/);
  assert.match(restoreSrc, /if\s*\(!check\(\)\)\s*return\s*null;/);

  assert.doesNotMatch(lpSrc, /import\s*\{\s*api\s*\}/);
  assert.match(lpSrc, /const offHost = bus\.on\('host',\s*\(\)\s*=>\s*dialogCtl\?\.close\(null\)\)/);
  assert.match(lpSrc, /draftKey:\s*`lead-prompt:\$\{hostID\}`/);
});
