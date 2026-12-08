import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';

// Production modal and Chat methods on the independent review's DOM/API fixture.
const readSource = name => fs.readFileSync(new URL(`../../js/${name}`, import.meta.url), 'utf8');
const agentSource = readSource('agent-chat.js');
const method = name => {
  const start = agentSource.indexOf(`  ${name === 'changeModel' ? 'async ' : ''}${name}(`);
  return agentSource.slice(start, agentSource.indexOf('\n  }', start) + '\n  }'.length) + '\n';
};
const uiSource = readSource('ui.js');
const sources = {
  'agent-chat.js': method('changeModel') + method('holdControlFocus'),
  'chat-model.js': readSource('chat-model.js'),
  'chat-model-model.js': readSource('chat-model-model.js'),
  'ui.js': uiSource.slice(uiSource.indexOf('export function modal('), uiSource.indexOf('// suggest:')),
};
const tick = () => new Promise(resolve => setImmediate(resolve));

function fixture(retainDisabled = false, dirty = false, engine = 'codex') {
  const listeners = new Map(), windowListeners = new Map();
  const add = (map, name, handler) => { if (!map.has(name)) map.set(name, new Set()); map.get(name).add(handler); };
  const remove = (map, name, handler) => map.get(name)?.delete(handler);
  const document = { activeElement: null, hidden: false,
    addEventListener: (name, handler) => add(listeners, name, handler),
    removeEventListener: (name, handler) => remove(listeners, name, handler) };
  class Element {
    constructor(selector = '', attrs = {}) { this.selector = selector; this.children = []; this.isConnected = true; this.value = ''; this.dataset = {}; this.style = {}; Object.assign(this, attrs); }
    append(...children) { this.children.push(...children.filter(child => child != null)); }
    contains(target) { return target === this || this.children.some(child => child instanceof Element && child.contains(target)); }
    setAttribute() {}
    addEventListener() {}
    getClientRects() { return this.isConnected && !this.hidden ? [{}] : []; }
    matches(selector) { return selector.split(',').some(part => this.selector.startsWith(part.trim())); }
    get classList() { return { add() {}, remove() {}, contains: () => false, toggle() {} }; }
    set disabled(value) { this.disabledValue = value; if (value && !retainDisabled && document.activeElement === this) document.activeElement = document.body; }
    get disabled() { return !!this.disabledValue; }
    focus() { if (this.disabled || !this.isConnected || this.hidden) return; document.activeElement = this; for (const handler of [...(listeners.get('focusin') || [])]) handler({ target: this }); }
    blur() { if (document.activeElement === this) document.activeElement = document.body; }
    remove() { if (this.contains(document.activeElement)) document.activeElement = document.body; this.isConnected = false; }
  }
  const h = (selector, attrs, ...children) => {
    if (!attrs || typeof attrs !== 'object' || attrs instanceof Element) { children.unshift(attrs); attrs = {}; }
    const element = new Element(selector, attrs); element.append(...children); return element;
  };
  document.body = h('body'); document.activeElement = document.body;
  const overlays = h('overlays'); document.getElementById = () => overlays;
  const walk = element => element instanceof Element ? [element, ...element.children.flatMap(walk)] : [];
  let host = 'host', dialog, registrations = 0, phase = 'catalog', post;
  const controls = [], focusScopes = new Set();
  const agent = { run: 'run', terminal: 'old', id: 'native', profile: 'Fixture', engine, state: 'done' };
  const scope = { document, h, icon: () => h('svg'), activeHostID: () => host,
    window: { addEventListener: (name, handler) => add(windowListeners, name, handler), removeEventListener: (name, handler) => remove(windowListeners, name, handler) },
    app: { wsId: 'ws', agents: { bound: () => new Map([['run', agent]]) } }, toast() {},
    captureFocusTarget: () => null, restoreFocus: previous => previous.focus(),
    registerDialog: control => {
      registrations++; controls.push(control);
      return { remove: () => { registrations--; controls.splice(controls.indexOf(control), 1); dialog = controls.at(-1); }, isTop: () => controls.at(-1) === control };
    },
    createImeGuard: () => ({ ownsKeyDown: () => false }), bindImeGuard: () => () => {},
    trackFields: () => ({ dirty: () => dirty }), focusableElements: root => walk(root).filter(element => /^(input|select|textarea|button)/.test(element.selector)),
    $$: () => [], menuOpen: () => false, defaultSize: () => ({ cols: 80, rows: 24 }), bus: { emit() {} },
  };
  vm.createContext(scope);
  vm.runInContext(sources['chat-model-model.js'].replaceAll('export ', ''), scope);
  vm.runInContext(sources['ui.js'].replaceAll('export function', 'function'), scope);
  vm.runInContext('globalThis.realModal = modal;', scope);
  scope.modal = options => {
    if (options.focusScope) focusScopes.add(options.focusScope);
    return scope.realModal({ ...options, init: control => { phase = 'dialog'; dialog = control; options.init?.(control); } });
  };
  vm.runInContext(sources['chat-model.js'].replace(/^import .*;\n/gm, '').replace('export async function', 'async function'), scope);
  scope.chatModelModule = { switchChatModel: scope.switchChatModel };
  vm.runInContext(`class Chat { ${sources['agent-chat.js'].replace("await import('./chat-model.js')", 'globalThis.chatModelModule')} } globalThis.Chat = Chat;`, scope);
  const identity = { engine, run: 'run', session: 'native' };
  const chat = Object.assign(new scope.Chat(), { active: true, identity, p: { hostID: 'host', ws: 'ws', id: 'old', agent: { run: 'run', engine } },
    pending: [], notice: {}, modelBtn: h('button'), input: h('textarea'), updateComposer() {}, saveDraft() {}, poll() {},
    sessionContext() { return { identity: this.identity, hostID: 'host', ws: 'ws', run: 'run' }; },
    sameSession(context) { return !this.disposed && this.identity === context.identity && this.p.agent.run === context.run; },
    modelDraftOwner: owner => owner, handoffModelDraft: () => ({}),
    api: { agent: async () => agent, modelTiers: async () => ({ tiers: [{ profile: 'Fixture', engine, model: 'A', available: true }] }),
      switchModel: async (_run, model) => { phase = 'in-place'; post = model; return { switched: true, model }; },
      restartAgent: async (_run, body) => { phase = 'restart'; post = body.model; throw Error('fixture restart failure'); } } });
  chat.modelBtn.focus();
  const released = () => {
    assert.equal(registrations, 0);
    for (const scope of focusScopes) assert.equal(scope.size, 0);
    for (const map of [listeners, windowListeners]) for (const handlers of map.values()) assert.equal(handlers.size, 0);
  };
  const close = value => dialog.close(value);
  const primaryLabel = engine === 'claude' ? '切换模型' : '按所选模型重启并恢复';
  const confirm = () => walk(dialog.box).find(element => element.children.includes(primaryLabel)).onclick();
  const select = () => walk(dialog.box).find(element => element.selector === 'select.text');
  const input = () => walk(dialog.box).find(element => element.selector === 'input.text');
  return { chat, scope, document, other: h('textarea'), close, confirm, select, input, released, post: () => post,
    requestClose: () => walk(dialog.box).find(element => element.selector.includes('dlg-close')).onclick(),
    button: label => walk(dialog.box).find(element => element.children.includes(label)),
    dialogs: () => controls.length,
    blurWindow: () => { for (const handler of [...(windowListeners.get('blur') || [])]) handler(); },
    phase: () => phase, host: value => { host = value; } };
}

for (const retainDisabled of [false, true]) {
  test(`cancel restores original opener; retainDisabled=${retainDisabled}`, async () => {
    const fixtureState = fixture(retainDisabled), pending = fixtureState.chat.changeModel(); await tick();
    assert.equal(fixtureState.phase(), 'dialog'); fixtureState.close(null); await pending;
    fixtureState.released(); assert.equal(fixtureState.document.activeElement, fixtureState.chat.modelBtn);
  });
  test(`A -> manual B -> A reaches actual request body; retainDisabled=${retainDisabled}`, async () => {
    const fixtureState = fixture(retainDisabled), pending = fixtureState.chat.changeModel(); await tick();
    const select = fixtureState.select(), input = fixtureState.input();
    select.value = 'A'; select.onchange({ target: select }); input.value = 'B'; input.oninput();
    assert.equal(select.value, ''); select.value = 'A'; select.onchange({ target: select });
    fixtureState.confirm(); await pending; fixtureState.released(); assert.equal(fixtureState.post(), 'A');
  });
  test(`custom model is preserved; retainDisabled=${retainDisabled}`, async () => {
    const fixtureState = fixture(retainDisabled), pending = fixtureState.chat.changeModel(); await tick();
    fixtureState.input().value = 'provider/custom'; fixtureState.input().oninput(); fixtureState.confirm();
    await pending; fixtureState.released(); assert.equal(fixtureState.post(), 'provider/custom');
  });
  test(`catalog failure respects newer focus even after blur; retainDisabled=${retainDisabled}`, async () => {
    const fixtureState = fixture(retainDisabled); let rejectCatalog;
    fixtureState.chat.api.modelTiers = () => new Promise((_resolve, reject) => { rejectCatalog = reject; });
    const pending = fixtureState.chat.changeModel(); await tick(); fixtureState.other.focus(); fixtureState.other.blur();
    rejectCatalog(Error('fixture catalog failure')); await pending; fixtureState.released();
    assert.equal(fixtureState.document.activeElement, fixtureState.document.body);
  });
  test(`restart failure respects newer focus even after blur; retainDisabled=${retainDisabled}`, async () => {
    const fixtureState = fixture(retainDisabled); let rejectRestart;
    fixtureState.chat.api.restartAgent = () => new Promise((_resolve, reject) => { rejectRestart = reject; });
    const pending = fixtureState.chat.changeModel(); await tick(); fixtureState.close('A'); await tick();
    fixtureState.other.focus(); fixtureState.other.blur(); rejectRestart(Error('fixture restart failure'));
    await pending; fixtureState.released(); assert.equal(fixtureState.document.activeElement, fixtureState.document.body);
  });
  test(`replacement owns successful focus; retainDisabled=${retainDisabled}`, async () => {
    const fixtureState = fixture(retainDisabled);
    fixtureState.scope.allPanes = () => [{ hostID: 'host', id: 'old' }, { hostID: 'host', id: 'new', chat: { notice: {}, setActive: () => fixtureState.other.focus() } }];
    fixtureState.scope.swapTerminal = () => { fixtureState.chat.disposed = true; fixtureState.chat.modelBtn.isConnected = false; return true; };
    fixtureState.chat.api.restartAgent = async () => ({ terminal: { id: 'new' } });
    const pending = fixtureState.chat.changeModel(); await tick(); fixtureState.close('A'); await pending;
    fixtureState.released(); assert.equal(fixtureState.document.activeElement, fixtureState.other);
  });
  for (const result of [null, 'A']) test(`modal new focus survives ${result === null ? 'cancel' : 'confirm/failure'}; retainDisabled=${retainDisabled}`, async () => {
    const fixtureState = fixture(retainDisabled), pending = fixtureState.chat.changeModel(); await tick();
    fixtureState.other.focus(); fixtureState.close(result); await pending; fixtureState.released();
    console.log(JSON.stringify({ head: sources.head, result, retainDisabled, actual: fixtureState.document.activeElement === fixtureState.chat.modelBtn ? 'old-model-button' : 'new-focus' }));
    assert.equal(fixtureState.document.activeElement === fixtureState.other, true, 'NEW_OWNER_MUST_SURVIVE_MODAL_CLOSE');
  });
  for (const change of ['host', 'workspace', 'run', 'native', 'dispose']) test(`stale modal ${change} preserves new focus; retainDisabled=${retainDisabled}`, async () => {
    const fixtureState = fixture(retainDisabled), pending = fixtureState.chat.changeModel(); await tick();
    if (change === 'host') fixtureState.host('other');
    if (change === 'workspace') fixtureState.scope.app.wsId = 'other';
    if (change === 'run') fixtureState.chat.p.agent.run = 'other';
    if (change === 'native') fixtureState.chat.identity = { ...fixtureState.chat.identity, session: 'other' };
    if (change === 'dispose') { fixtureState.chat.disposed = true; fixtureState.chat.modelBtn.isConnected = false; }
    fixtureState.other.focus(); fixtureState.close(null); await pending; fixtureState.released();
    assert.equal(fixtureState.document.activeElement === fixtureState.other, true, `STALE_${change}_MUST_PRESERVE_NEW_OWNER`);
    assert.equal(fixtureState.post(), undefined);
  });
}


for (const retainDisabled of [false, true]) {
  test(`modal internal controls retain ownership through restart failure; retainDisabled=${retainDisabled}`, async () => {
    const f = fixture(retainDisabled), pending = f.chat.changeModel(); await tick();
    f.select().focus(); f.input().focus(); f.button('取消').focus(); f.input().focus();
    f.input().value = 'A'; f.confirm(); await pending; f.released();
    assert.equal(f.post(), 'A'); assert.equal(f.document.activeElement, f.chat.modelBtn);
  });
  for (const result of [null, 'A']) {
    test(`modal newer owner stays lost after blur and dialog reentry; result=${result}; retainDisabled=${retainDisabled}`, async () => {
      const f = fixture(retainDisabled), pending = f.chat.changeModel(); await tick();
      f.other.focus(); f.other.blur(); f.input().focus();
      f.close(result);
      assert.equal(f.document.activeElement, f.document.body, 'modal itself must not restore the old opener');
      await pending; f.released(); assert.equal(f.document.activeElement, f.document.body);
    });
    test(`catalog newer owner is not reacquired by modal or confirm; result=${result}; retainDisabled=${retainDisabled}`, async () => {
      const f = fixture(retainDisabled); let resolveCatalog;
      f.chat.api.modelTiers = () => new Promise(resolve => { resolveCatalog = resolve; });
      const pending = f.chat.changeModel(); await tick(); f.other.focus(); f.other.blur();
      resolveCatalog({ tiers: [] }); await tick(); f.close(result); await pending; f.released();
      assert.equal(f.document.activeElement, f.document.body);
    });
  }
  test(`window blur prevents modal and restart from renewing ownership; retainDisabled=${retainDisabled}`, async () => {
    const f = fixture(retainDisabled), pending = f.chat.changeModel(); await tick();
    f.blurWindow(); f.input().focus(); f.close('A'); await pending; f.released();
    assert.equal(f.document.activeElement, f.document.body);
  });
  test(`invalid model stays in the real modal and ordinary cancel returns opener; retainDisabled=${retainDisabled}`, async () => {
    const f = fixture(retainDisabled), pending = f.chat.changeModel(); await tick();
    f.input().value = 'bad model'; f.confirm();
    assert.equal(f.dialogs(), 1); assert.equal(f.document.activeElement, f.input());
    f.requestClose(); await pending; f.released(); assert.equal(f.document.activeElement, f.chat.modelBtn);
  });
  test(`discard confirmation shares ownership across continue-editing and discard; retainDisabled=${retainDisabled}`, async () => {
    const f = fixture(retainDisabled, true), pending = f.chat.changeModel(); await tick();
    const originalInput = f.input(); originalInput.focus(); f.requestClose();
    assert.equal(f.dialogs(), 2); f.button('继续编辑').focus(); f.button('继续编辑').onclick(); await tick();
    assert.equal(f.dialogs(), 1); assert.equal(f.document.activeElement, originalInput);
    f.requestClose(); assert.equal(f.dialogs(), 2); f.button('放弃').focus(); f.button('放弃').onclick();
    await pending; f.released(); assert.equal(f.document.activeElement, f.chat.modelBtn); assert.equal(f.post(), undefined);
  });
  test(`discard confirmation preserves a newer owner before any modal restoration; retainDisabled=${retainDisabled}`, async () => {
    const f = fixture(retainDisabled, true), pending = f.chat.changeModel(); await tick();
    f.requestClose(); assert.equal(f.dialogs(), 2); f.other.focus(); f.button('放弃').onclick();
    assert.equal(f.document.activeElement, f.other, 'nested modal cannot restore its parent input');
    await pending; f.released(); assert.equal(f.document.activeElement, f.other);
  });
  for (const boundary of ['run', 'native']) test(`stale ${boundary} blocks actual confirmation restore and restart; retainDisabled=${retainDisabled}`, async () => {
    const f = fixture(retainDisabled), pending = f.chat.changeModel(); await tick();
    if (boundary === 'run') f.chat.p.agent.run = 'other';
    else f.chat.identity = { ...f.chat.identity, session: 'other' };
    f.other.focus(); f.input().value = 'A'; f.confirm();
    assert.equal(f.document.activeElement, f.other); await pending; f.released();
    assert.equal(f.document.activeElement, f.other); assert.equal(f.post(), undefined);
  });
}

test('Claude in-place dialog confirms with 切换模型 and restores opener focus cleanly', async () => {
  const f = fixture(false, false, 'claude'), pending = f.chat.changeModel(); await tick();
  f.input().value = 'claude-opus-5-5'; f.input().oninput();
  f.confirm(); await pending; f.released();
  assert.equal(f.phase(), 'in-place');
  assert.equal(f.post(), 'claude-opus-5-5');
  assert.equal(f.document.activeElement, f.chat.modelBtn);
});

test('shared modal without Chat ownership options still restores its opener', async () => {
  const f = fixture(); f.other.focus();
  const pending = f.scope.modal({ title: '普通对话框', body: f.scope.h('p', '正文') });
  f.close(null); await pending; f.released(); assert.equal(f.document.activeElement, f.other);
});
