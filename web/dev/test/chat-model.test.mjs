import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { chatModelOptions, chatModelBlock, chatModelNameOK, mergeChatModelCandidates, modelSourceLabel } from '../../js/chat-model-model.js';

test('choices use only this profile and engine, without attribution patterns or missing profiles', () => {
  const row = (cli, engine, model, rest = {}) => ({ cli, profile: cli, engine, model, available: true, ...rest });
  const tiers = [row('A', 'claude', 'configured'), row('A', 'claude', 'configured'), row('A', 'codex', 'wrong-engine'),
    row('wrapper-command', 'claude', 'by-command', { profile: 'A' }), row('B', 'claude', 'other-account'), row('A', 'claude', 'wildcard/*'), row('A', 'claude', ''), row('A', 'claude', 'missing', { available: false }), row('A', 'claude', 'blocked', { problem: 'missing CLI' })];
  assert.deepEqual(chatModelOptions(tiers, { profile: 'A', engine: 'claude' }), ['configured', 'by-command']);
  assert.deepEqual(chatModelOptions(tiers, { profile: 'unknown', engine: 'claude' }), []);
  assert.deepEqual(chatModelOptions(tiers, { profile: 'A', engine: 'codex' }), ['wrong-engine']);
  for (const name of ['', '-bad', 'name with space', 'bad\nname', 'bad\x00name', 'model*', 'model?', '[alias]', 'x'.repeat(201)]) assert.equal(chatModelNameOK(name), false, name);
  for (const name of ['exact-model', 'provider/model:version', 'model@release']) assert.equal(chatModelNameOK(name), true);
});

const source = fs.readFileSync(new URL('../../js/chat-model.js', import.meta.url), 'utf8').replace(/^import .*;\n/gm, '').replace('export async function', 'async function');
const deferred = () => { let resolve, reject; const promise = new Promise((a, b) => { resolve = a; reject = b; }); return { promise, resolve, reject }; };
const modelStateOf = agent => ({ run: agent.run, terminal: agent.terminal, id: agent.id, engine: agent.engine,
  profile: agent.profile, state: agent.state, usage: agent.usage || {},
  modelSelection: agent.modelSelection, defaultModel: agent.defaultModel, effort: agent.effort });
function fixture(engine = 'codex') {
  const writes = [], swaps = [], dialogs = [], events = [], save = [];
  let stateCalls = 0, detailCalls = 0;
  let host = 'host', session = 'native', dialogResult = 'explicit-model';
  const p = { hostID: host, ws: 'workspace', id: 'old-terminal', agent: { run: 'run', engine }, info: {} };
  const context = { hostID: host, ws: p.ws, run: 'run', identity: { run: 'run', engine, session } };
  const agent = { run: 'run', terminal: 'old-terminal', id: 'native', profile: 'Fixture', engine, state: 'done', usage: { model: 'observed-model' } };
  const replacement = { notice: {}, setActive(value, user) { this.active = value; this.user = user; } };
  const result = { resumed: true, terminal: { id: 'new-terminal', agent: { run: 'run' } }, old: p.id };
  const chat = { p, identity: context.identity, pending: [], attachments: [{ kind: 'file', text: '/private/file' }],
    input: { value: 'unsent draft', selectionStart: 3 }, notice: {}, modelBtn: { disabled: false, focus() {}, blur() {} },
    holdControlFocus: () => () => {}, poll() {},
    sameSession: () => !chat.disposed && (chat.identity?.session || '') === session && chat.p.hostID === context.hostID && chat.p.ws === context.ws && (chat.p.agent?.run || '') === context.run,
    saveDraft: () => save.push(chat.input.value),
    modelDraftOwner: owner => owner,
    handoffModelDraft: owner => ({ session: owner.identity?.session || 'unbound', text: chat.input.value, refs: [...chat.attachments], caret: chat.input.selectionStart }),
    api: { agent: async () => { detailCalls++; return agent; },
      agentModelState: async () => { stateCalls++; return modelStateOf(agent); },
      modelTiers: async () => ({ tiers: [{ cli: 'Fixture', profile: 'Fixture', engine, model: 'configured', available: true }] }),
      switchModel: async (...args) => { writes.push({ kind: 'switchModel', args }); return { switched: true, model: args[1], message: `Set model to ${args[1]}` }; },
      terminalModel: async (...args) => { writes.push({ kind: 'terminalModel', args }); return { switched: true, model: args[1].model, message: `Set model to ${args[1].model}` }; },
      interruptAgent: async (...args) => { writes.push({ kind: 'interruptAgent', args }); return { ok: true }; },
      interruptTerminal: async (...args) => { writes.push({ kind: 'interruptTerminal', args }); return { ok: true }; },
      enqueue: async (...args) => { writes.push({ kind: 'enqueue', args }); return { ok: true, queued: true }; },
      restartAgent: async (...args) => { writes.push(args); return result; } },
  };
  const h = (selector, attrs, ...children) => {
    if (!attrs || typeof attrs !== 'object' || attrs.selector) { children.unshift(attrs); attrs = {}; }
    return { selector, value: attrs.value || '', attrs, children, focus() {} };
  };
  const app = { wsId: p.ws, agents: { bound: () => new Map([['run', agent]]) } };
  const scope = { h, app, chatModelOptions, chatModelBlock, chatModelNameOK, mergeChatModelCandidates, modelSourceLabel, activeHostID: () => host,
    setTimeout: fn => globalThis.setTimeout(fn, 1),
    modal: async options => { dialogs.push(options); return typeof dialogResult === 'function' ? dialogResult(options) : dialogResult; },
    allPanes: () => [{ hostID: 'host', id: p.id }, { hostID: 'host', id: result.terminal.id, chat: replacement }],
    adoptTerminal: () => { throw Error('a visible old pane must keep the swap guard'); },
    swapTerminal: (...args) => { swaps.push(args); return true; }, defaultSize: () => ({ cols: 80, rows: 24 }), bus: { emit: event => events.push(event) } };
  vm.runInNewContext(`${source}\nglobalThis.switchModel = switchChatModel;`, scope);
  return { chat, context, agent, app, replacement, writes, swaps, dialogs, save, events, result,
    stateCalls: () => stateCalls, detailCalls: () => detailCalls,
    run: () => scope.switchModel(chat, context), host: value => { host = value; }, session: value => { session = value; }, dialog: value => { dialogResult = value; } };
}

test('claude selection switches in-place via switchModel with resume:false and keeps pane & draft intact', async () => {
  const f = fixture('claude');
  await f.run();
  assert.equal(f.writes.length, 1);
  assert.equal(f.writes[0].kind, 'switchModel');
  const [run, model, opts] = f.writes[0].args;
  assert.equal(run, 'run'); assert.equal(model, 'explicit-model');
  assert.equal(opts.resume, false); assert.equal(opts.target, f.context.identity);
  assert.equal(f.swaps.length, 0, 'Claude in-place switch never kills or swaps the PTY');
  assert.equal(f.chat.input.value, 'unsent draft');
  assert.match(f.chat.notice.textContent, /已将模型切换为 explicit-model/);
  assert.deepEqual(f.events, ['agents-changed']);
});

test('codex selection uses a pinned-host restart and transfers the latest draft and attachments', async () => {
  const f = fixture('codex'), response = deferred();
  f.chat.api.restartAgent = (...args) => { f.writes.push(args); return response.promise; };
  const switching = f.run();
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(f.writes.length, 1);
  const [run, body] = f.writes[0];
  assert.equal(run, 'run'); assert.equal(body.model, 'explicit-model'); assert.equal(body.target, f.context.identity);
  assert.equal(body.force, false); assert.equal(body.profile, undefined, 'saved launch profile is authoritative');
  assert.ok(f.dialogs[0].body.children.some(child => child && typeof child === 'object' && child.children.includes('空闲时重启 CLI，并恢复同一个会话。保留历史和未发送草稿，继续在当前主机运行；后续请求使用所选模型。')));
  f.chat.input.value = 'typed while restarting'; f.chat.input.selectionStart = 8;
  response.resolve(f.result); await switching;
  assert.equal(f.swaps[0][0], 'old-terminal'); assert.equal(f.swaps[0][1], f.result.terminal);
  assert.equal(f.replacement.resumedDraft.text, 'typed while restarting'); assert.equal(f.replacement.resumedDraft.caret, 8);
  assert.equal(f.replacement.resumedDraft.session, 'native'); assert.equal(f.replacement.resumedDraft.refs[0].text, '/private/file');
  assert.equal(f.replacement.pending, f.chat.pending); assert.equal(f.replacement.active, true); assert.equal(f.replacement.user, true);
  assert.match(f.replacement.notice.textContent, /等待 CLI 报告/); assert.deepEqual(f.events, ['agents-changed']);
});

test('unsupported engines and in-flight delivery block switching; working/waiting/unmanaged Claude open popover cleanly without restarting', async () => {
  for (const setup of [f => { f.chat.identity.engine = 'other'; f.chat.p.agent.engine = 'other'; }, f => { f.chat.uploading = true; }, f => { f.chat.pending = [{ text: 'in flight' }]; }]) {
    const f = fixture('codex'); setup(f); await f.run();
    assert.equal(f.dialogs.length, 0); assert.equal(f.writes.length, 0); assert.equal(f.swaps.length, 0); assert.ok(f.chat.notice.textContent);
  }
  // Claude working opens dialog offering 本轮结束后切换 + 打断并切换 (queues /model on primary).
  const w = fixture('claude'); w.agent.state = 'working';
  w.dialog(options => {
    const labels = Array.from(options.buttons, b => b.label);
    assert.deepEqual(labels, ['取消', '打断并切换', '本轮结束后切换']);
    const input = dialogField(options, 'input.text'); input.value = 'claude-opus-5-5';
    return options.buttons.find(b => b.primary).onClick();
  });
  await w.run();
  assert.equal(w.swaps.length, 0);
  assert.equal(w.writes[0].kind, 'enqueue');
  assert.equal(w.writes[0].args[1].text, '/model claude-opus-5-5');
  assert.equal(w.writes[0].args[1].when, 'auto');

  // Unmanaged Claude opens dialog and switches in-place via terminalModel.
  const u = fixture('claude');
  u.chat.p.agent = null; u.context.run = ''; u.chat.identity = { engine: 'claude', session: 'native' };
  u.context.identity = u.chat.identity; u.chat.p.info = { unmanaged: { engine: 'claude', state: 'done' } };
  await u.run();
  assert.equal(u.dialogs.length, 1);
  assert.equal(u.writes[0].kind, 'terminalModel');
  assert.equal(u.writes[0].args[1].model, 'explicit-model');
});

test('cancel and invalid input leave the session and draft intact', async () => {
  const f = fixture('codex'); f.dialog(null); await f.run();
  assert.equal(f.writes.length, 0); assert.equal(f.chat.input.value, 'unsent draft');
  f.dialog(options => { const confirm = options.buttons.find(b => b.primary); assert.equal(confirm.onClick(), false); return null; });
  await f.run(); assert.equal(f.writes.length, 0);
});

function dialogField(options, selector) {
  const walk = node => node && typeof node === 'object' ? [node, ...(node.children || []).flatMap(walk)] : [];
  return walk(options.body).find(node => node.selector === selector);
}

test('picker model provenance leaves a different snapshot observation unknown', async () => {
  const f = fixture(); f.agent.id = 'previous-native'; f.agent.modelSelection = 'saved-launch';
  f.dialog(options => {
    assert.doesNotMatch(JSON.stringify(options.body), /observed-model/, 'the picker must not attribute a previous native session model to this session');
    assert.match(JSON.stringify(options.body), /尚未报告/);
    assert.equal(dialogField(options, 'input.text').value, 'saved-launch');
    return null;
  });
  await f.run(); assert.equal(f.writes.length, 0);
});

test('picker model provenance never prefills the previous terminal launch selection', async () => {
  const f = fixture(); f.agent.terminal = 'previous-terminal'; f.agent.modelSelection = 'previous-selection';
  f.dialog(options => {
    assert.equal(dialogField(options, 'input.text').value, '', 'the picker must wait for the current launch selection');
    assert.doesNotMatch(JSON.stringify(options.body), /observed-model|previous-selection/);
    return null;
  });
  await f.run(); assert.equal(f.writes.length, 0);
});

test('manual edit resets the preset so selecting the same configured model applies it again', async () => {
  const f = fixture();
  f.dialog(options => {
    const select = dialogField(options, 'select.text'), input = dialogField(options, 'input.text');
    const choose = value => {
      if (select.value === value) return; // Native select emits no change for the same option.
      select.value = value; select.attrs.onchange({ target: select });
    };
    choose('configured');
    input.value = 'manual-model'; input.attrs.oninput();
    assert.equal(select.value, '', 'manual input returns the preset to its placeholder');
    choose('configured');
    assert.equal(input.value, 'configured');
    return options.buttons.find(b => b.primary).onClick();
  });
  await f.run();
  assert.equal(f.writes[0][1].model, 'configured');
});

test('a complete custom model is not overwritten by preset synchronization', async () => {
  const f = fixture();
  f.dialog(options => {
    const select = dialogField(options, 'select.text'), input = dialogField(options, 'input.text');
    select.value = 'configured'; select.attrs.onchange({ target: select });
    input.value = 'provider/custom-model'; input.attrs.oninput();
    assert.equal(select.value, '');
    assert.equal(input.value, 'provider/custom-model');
    return options.buttons.find(b => b.primary).onClick();
  });
  await f.run();
  assert.equal(f.writes[0][1].model, 'provider/custom-model');
});

for (const change of ['host', 'workspace', 'session', 'run', 'disposed']) for (const boundary of ['catalog', 'dialog', 'restart']) test(`stale ${boundary} result cannot affect a new ${change}`, async () => {
  const f = fixture(), pending = deferred();
  if (boundary === 'catalog') f.chat.api.modelTiers = () => pending.promise;
  if (boundary === 'dialog') f.dialog(() => pending.promise);
  if (boundary === 'restart') f.chat.api.restartAgent = (...args) => { f.writes.push(args); return pending.promise; };
  const switching = f.run(); await new Promise(resolve => setImmediate(resolve));
  if (change === 'host') f.host('other');
  if (change === 'workspace') f.app.wsId = 'other';
  if (change === 'session') f.session('other');
  if (change === 'run') f.chat.p.agent.run = 'other';
  if (change === 'disposed') f.chat.disposed = true;
  pending.resolve(boundary === 'catalog' ? { tiers: [] } : boundary === 'dialog' ? 'explicit-model' : f.result);
  await switching;
  assert.equal(f.swaps.length, 0); assert.equal(f.writes.length, boundary === 'restart' ? 1 : 0);
  assert.equal(f.chat.input.value, 'unsent draft');
});

test('restart failure preserves input and attachment references without replacing the pane', async () => {
  const f = fixture(); f.chat.api.restartAgent = async () => { throw Error('fixture refused busy'); };
  await assert.rejects(f.run(), /fixture refused busy/);
  assert.equal(f.swaps.length, 0); assert.equal(f.chat.input.value, 'unsent draft'); assert.equal(f.chat.attachments[0].text, '/private/file');
});

test('a picker module loaded after session navigation leaves the current notice and draft untouched', async () => {
  const f = fixture(); f.session('new-session'); f.chat.notice.textContent = 'current notice';
  await f.run();
  assert.equal(f.chat.notice.textContent, 'current notice'); assert.equal(f.dialogs.length, 0); assert.equal(f.writes.length, 0);
  assert.equal(f.chat.input.value, 'unsent draft');
});

test('managed picker reads the lightweight model-state projection and never the full detail', async () => {
  const f = fixture('codex');
  f.dialog(null);
  await f.run();
  assert.equal(f.stateCalls(), 1);
  assert.equal(f.detailCalls(), 0, 'process/images detail is never requested for the picker');
});

test('older hosts without the projection and unknown-route 404 fall back to the full detail', async () => {
  const old = fixture('codex');
  delete old.chat.api.agentModelState;
  old.dialog(null);
  await old.run();
  assert.equal(old.detailCalls(), 1);

  const missing = fixture('codex');
  missing.chat.api.agentModelState = async () => { throw Object.assign(Error('no route'), { status: 404 }); };
  missing.dialog(null);
  await missing.run();
  assert.equal(missing.detailCalls(), 1);
});

test('a real projection failure propagates without falling back to full detail', async () => {
  const f = fixture('codex');
  f.chat.api.agentModelState = async () => { throw Object.assign(Error('projection failed'), { status: 500 }); };
  await assert.rejects(f.run(), /projection failed/);
  assert.equal(f.detailCalls(), 0);
  assert.equal(f.dialogs.length, 0);
});

test('picker state comes from the fresh projection, not a stale idle card', async () => {
  const f = fixture('codex');
  f.agent.state = 'done';
  f.chat.api.agentModelState = async () => ({ ...modelStateOf(f.agent), state: 'working' });
  f.dialog(options => {
    assert.deepEqual(Array.from(options.buttons, b => b.label), ['取消', '在终端打开 /model', '打断并重启切换']);
    return null;
  });
  await f.run();
  assert.equal(f.dialogs.length, 1);
  assert.equal(f.detailCalls(), 0);
});

test('Claude interrupt waits on fresh projection states, not the stale card, and never full detail', async () => {
  const f = fixture('claude');
  const states = ['working', 'working', 'done'];
  f.agent.state = 'done';
  let reads = 0;
  f.chat.api.agentModelState = async () => ({ ...modelStateOf(f.agent), state: states[Math.min(reads++, states.length - 1)] });
  f.dialog(options => {
    const input = dialogField(options, 'input.text'); input.value = 'claude-next';
    return options.buttons.find(b => b.label === '打断并切换').onClick();
  });
  await f.run();
  assert.equal(reads, 3, 'open read plus two idle polls');
  assert.equal(f.detailCalls(), 0);
  assert.deepEqual(f.writes.map(w => w.kind), ['interruptAgent', 'switchModel']);
  assert.equal(f.writes[1].args[1], 'claude-next');
  assert.equal(f.writes[1].args[2].resume, false);
  assert.match(f.chat.notice.textContent, /已将模型切换为 claude-next/);
});

test('Codex interrupt-restart idle wait treats a missing run as gone with only the legacy 404 fallback', async () => {
  const f = fixture('codex');
  let reads = 0, legacyReads = 0;
  const gone = () => Object.assign(Error('gone'), { status: 404 });
  f.chat.api.agentModelState = async () => {
    if (reads++ === 0) return { ...modelStateOf(f.agent), state: 'working' };
    throw gone();
  };
  f.chat.api.agent = async () => { legacyReads++; throw gone(); };
  f.agent.state = 'done';
  f.dialog(options => {
    const input = dialogField(options, 'input.text'); input.value = 'codex-next';
    return options.buttons.find(b => b.label === '打断并重启切换').onClick();
  });
  await f.run();
  assert.equal(reads, 2);
  assert.equal(legacyReads, 1, 'only the 404 path falls back to legacy detail');
  assert.equal(f.writes[0].kind, 'interruptAgent');
  assert.equal(f.writes[1][1].model, 'codex-next');
  assert.equal(f.writes[1][1].target.session, 'native');
});

test('older hosts still poll the full detail during the idle wait', async () => {
  const f = fixture('claude');
  delete f.chat.api.agentModelState;
  let reads = 0;
  f.chat.api.agent = async () => ({ ...modelStateOf(f.agent), state: ++reads === 1 ? 'working' : 'done' });
  f.dialog(options => {
    const input = dialogField(options, 'input.text'); input.value = 'claude-old';
    return options.buttons.find(b => b.label === '打断并切换').onClick();
  });
  await f.run();
  assert.equal(reads, 2, 'open read plus one idle poll');
  assert.deepEqual(f.writes.map(w => w.kind), ['interruptAgent', 'switchModel']);
});
