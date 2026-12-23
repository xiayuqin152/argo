import test from 'node:test';
import assert from 'node:assert/strict';
import vm from 'node:vm';
import { overlayPage } from './support/overlay-page.mjs';

const flush = () => new Promise(setImmediate);
const key = (p, key, code, mods = {}, target = p.document.activeElement) => p.dispatch(target, 'keydown', { key, code, keyCode: key === 'Enter' ? 13 : 0, ...mods });
const escape = (p) => key(p, 'Escape', 'Escape');
function terminalCommands(p) {
  for (const [id, binding] of [['splitTerminal', 'Mod+D'], ['closeTab', 'Mod+W'], ['focusTab1', 'Mod+1']]) {
    p.commands.register(id, { title: id, key: binding, run: () => p.calls.push(id) });
  }
}

test('control: direct ordinary modal shields page/native commands and restores its opener', async () => {
  const p = await overlayPage();
  terminalCommands(p);
  const pending = p.ui.modal({ title: 'direct modal', body: p.util.h('input') });
  key(p, 'd', 'KeyD', { metaKey: true });
  assert.equal(p.window.loom.command('splitTerminal'), true);
  assert.equal(p.window.loom.command('closeTab'), true);
  assert.deepEqual(p.calls, []);
  assert.equal(p.ui.dialogOpen(), true);
  escape(p);
  assert.equal(await pending, null);
  assert.equal(p.document.activeElement === p.terminal, true);
});

for (const mac of [true, false]) for (const entry of ['page', 'native']) {
  test(`K01: palette shields ${entry} background commands (${mac ? 'Mac' : 'Ctrl'}) and owns closeTab`, async () => {
    const p = await overlayPage({ mac });
    terminalCommands(p);
    // Shielding precedes enabled(), including a close command with no workspace.
    let enabledChecks = 0;
    p.commands.register('disabled', { title: 'disabled', key: 'Mod+G', enabled: () => { enabledChecks++; return false; }, run: () => p.calls.push('disabled') });
    p.palette.openPalette('commands');
    const checksAtOpen = enabledChecks;
    const mods = mac ? { metaKey: true } : { ctrlKey: true };
    for (const [id, k, code] of [['splitTerminal', 'd', 'KeyD'], ['focusTab1', '1', 'Digit1'], ['disabled', 'g', 'KeyG']]) {
      if (entry === 'native') assert.equal(p.window.loom.command(id), true);
      else assert.equal(key(p, k, code, mods).defaultPrevented, true);
      assert.deepEqual(p.calls, [], `${id} stays behind the palette`);
      assert.equal(p.palette.paletteOpen(), true);
    }
    assert.equal(enabledChecks, checksAtOpen, 'blocked shortcuts never evaluate background command availability');
    if (entry === 'native') assert.equal(p.window.loom.command('closeTab'), true);
    else assert.equal(key(p, 'w', 'KeyW', mods).defaultPrevented, true);
    assert.equal(p.palette.paletteOpen(), false, 'closeTab closes only the palette');
    assert.deepEqual(p.calls, []);
    assert.equal(p.document.activeElement === p.terminal, true);
    if (entry === 'native') assert.equal(p.window.loom.command('splitTerminal'), true);
    else key(p, 'd', 'KeyD', mac ? mods : { ctrlKey: true, altKey: true });
    assert.deepEqual(p.calls, ['splitTerminal'], 'normal dispatch resumes after closing');
  });
}

test('K01: palette keeps local navigation, caret keys, IME and explicit command selection', async () => {
  const p = await overlayPage();
  terminalCommands(p);
  p.commands.register('caret', { title: 'caret', key: 'Mod+ArrowUp', textKey: true, run: () => p.calls.push('caret') });
  p.palette.openPalette('commands');
  const input = p.document.activeElement;
  const first = input.getAttribute('aria-activedescendant');
  key(p, 'ArrowDown', 'ArrowDown');
  assert.notEqual(input.getAttribute('aria-activedescendant'), first);
  key(p, 'ArrowUp', 'ArrowUp');
  assert.equal(input.getAttribute('aria-activedescendant'), first);
  assert.equal(key(p, 'Tab', 'Tab').defaultPrevented, true);
  assert.equal(key(p, 'ArrowUp', 'ArrowUp', { metaKey: true }).defaultPrevented, true, 'palette keeps its existing local arrow navigation');
  key(p, 'd', 'KeyD', { metaKey: true, isComposing: true, keyCode: 229 });
  assert.deepEqual(p.calls, []);
  p.palette.openPalette('commands', 'splitTerminal');
  key(p, 'Enter', 'Enter');
  assert.deepEqual(p.calls, ['splitTerminal'], 'explicitly selected command still runs');
  assert.equal(p.palette.paletteOpen(), false);
  assert.equal(p.document.activeElement === p.terminal, true);
});

for (const mac of [true, false]) {
  const mods = mac ? { metaKey: true } : { ctrlKey: true };
  const overrides = (p, entries) => {
    // The production registry checks its realm's Map, as settings supplies it.
    const map = vm.runInContext('new Map()', p.context);
    for (const [id, spec] of entries) map.set(id, spec);
    p.commands.setOverrides(map);
  };
  for (const binding of ['registered', 'overridden']) {
    test(`K01 rework: ${binding} modified arrows navigate the palette (${mac ? 'Mac' : 'Ctrl'})`, async () => {
      const p = await overlayPage({ mac });
      terminalCommands(p);
      if (binding === 'registered') {
        p.commands.register('splitTerminal', { title: 'splitTerminal', key: 'Mod+ArrowDown', run: () => p.calls.push('splitTerminal') });
        p.commands.register('focusTab1', { title: 'focusTab1', key: 'Mod+ArrowUp', run: () => p.calls.push('focusTab1') });
      } else overrides(p, [['splitTerminal', 'Mod+ArrowDown'], ['focusTab1', 'Mod+ArrowUp']]);
      assert.equal(p.commands.get('splitTerminal').keys.some(k => k.key === 'arrowdown'), true, 'the effective binding really collides');
      p.palette.openPalette('commands');
      const options = p.document.querySelectorAll('li[role=option]');
      assert.ok(options.length >= 2, 'distinct options make navigation observable');
      const input = p.document.activeElement;
      assert.equal(input.getAttribute('aria-activedescendant'), 'pal-0');
      assert.equal(p.window.loom.command('splitTerminal'), true, 'native entry stays handled without a local key event');
      assert.equal(input.getAttribute('aria-activedescendant'), 'pal-0');
      assert.equal(key(p, 'ArrowDown', 'ArrowDown', mods).defaultPrevented, true);
      assert.equal(input.getAttribute('aria-activedescendant'), 'pal-1', 'the palette local handler must move the active row');
      assert.equal(key(p, 'ArrowUp', 'ArrowUp', mods).defaultPrevented, true);
      assert.equal(input.getAttribute('aria-activedescendant'), 'pal-0');
      assert.deepEqual(p.calls, [], 'neither background command ran');
      overrides(p, [['splitTerminal', 'Mod+D'], ['focusTab1', 'Mod+1']]);
      key(p, 'ArrowDown', 'ArrowDown', mods);
      assert.equal(input.getAttribute('aria-activedescendant'), 'pal-1', 'moving the mapping away preserves the same navigation');
      key(p, 'w', 'KeyW', mods);
      assert.equal(p.palette.paletteOpen(), false, 'closeTab keeps its palette-only behavior');
      assert.deepEqual(p.calls, []);
    });
  }
  test(`K01 rework: colliding Tab, Enter and Escape keep palette local behavior (${mac ? 'Mac' : 'Ctrl'})`, async () => {
    const p = await overlayPage({ mac });
    terminalCommands(p);
    p.commands.register('chosen', { title: 'chosen', run: () => p.calls.push('chosen') });
    overrides(p, [['splitTerminal', 'Mod+Tab']]);
    p.palette.openPalette('commands', 'chosen');
    const input = p.document.activeElement;
    assert.equal(key(p, 'Tab', 'Tab', mods).defaultPrevented, true);
    assert.equal(p.document.activeElement === input, true);
    assert.deepEqual(p.calls, []);
    overrides(p, [['splitTerminal', 'Mod+Enter']]);
    key(p, 'Enter', 'Enter', mods);
    assert.deepEqual(p.calls, ['chosen'], 'explicit palette selection runs while the colliding background action stays blocked');
    assert.equal(p.palette.paletteOpen(), false);
    overrides(p, [['splitTerminal', 'Mod+Escape']]);
    p.palette.openPalette('commands');
    key(p, 'Escape', 'Escape', mods);
    assert.equal(p.palette.paletteOpen(), false);
    assert.deepEqual(p.calls, ['chosen']);
  });
}

test('K02: palette → Quick Open → Esc restores the original terminal across async results', async () => {
  let finishList;
  const p = await overlayPage({ fileList: () => new Promise(resolve => { finishList = resolve; }) });
  p.commands.register('quickOpen', { title: '快速打开文件', run: () => p.quick.openQuickOpen() });
  p.palette.openPalette('commands', '快速打开文件');
  key(p, 'Enter', 'Enter');
  assert.equal(p.ui.dialogOpen(), true);
  assert.equal(p.document.activeElement.getAttribute('aria-label'), '快速打开文件');
  escape(p);
  await flush();
  finishList({ data: { items: [{ path: '/repo/late.txt' }] } });
  await flush();
  assert.equal(p.document.activeElement === p.terminal, true, 'late file results cannot steal the restored opener');
  assert.deepEqual(p.opened, []);
});

test('K02: Quick Open deliberate selection preserves its new file focus', async () => {
  const p = await overlayPage();
  p.commands.register('quickOpen', { title: '快速打开文件', run: () => p.quick.openQuickOpen() });
  p.palette.openPalette('commands', '快速打开文件');
  key(p, 'Enter', 'Enter');
  await flush();
  assert.equal(p.document.querySelectorAll('.qo-row').length, 1);
  key(p, 'Enter', 'Enter');
  await flush();
  assert.equal(p.opened.length, 1);
  assert.equal(p.opened[0].path, '/repo/中文.txt');
  assert.equal(p.document.activeElement === p.destination, true);
  assert.equal(p.ui.dialogOpen(), false);
});

const quickRows = (p) => [...p.document.querySelectorAll('.qo-row .qo-name')].map((el) => el.textContent);
function setQuickScope(p, { hostID = 'self', ws = 'w1', ctx = 'root:/repo', root = '/repo' } = {}) {
  Object.assign(p.app, { hostID, wsId: ws, ws: { id: ws, projectId: 'p1' }, roots: [root] });
  p.app.ui.ctx = ctx;
}

test('Quick Open scope: same-scope reentry refreshes without resetting the query', async () => {
  const requests = [];
  const p = await overlayPage({ fileList: async (ws, root, { refresh } = {}) => {
    requests.push({ ws, root, refresh });
    return { data: { items: [{ path: `${root}/${ws}.txt` }] } };
  } });
  p.quick.openQuickOpen();
  await flush();
  const input = p.document.activeElement;
  input.value = 'w1';
  p.dispatch(input, 'input');
  // A forced redraw may repeat the current context; that is not a scope move.
  p.util.bus.emit('context', 'root:/repo');
  assert.equal(p.ui.dialogOpen(), true);
  p.quick.openQuickOpen();
  await flush();
  assert.equal(p.document.activeElement === input, true);
  assert.equal(input.value, 'w1');
  assert.equal(p.document.querySelectorAll('.quick-open-dialog').length, 1);
  assert.deepEqual(requests, [
    { ws: 'w1', root: '/repo', refresh: false },
    { ws: 'w1', root: '/repo', refresh: true },
  ]);
});

for (const [event, next] of [
  ['host', { hostID: 'remote' }],
  ['workspace', { ws: 'w2', ctx: 'root:/new', root: '/new' }],
  ['context', { ctx: 'root:/new', root: '/new' }],
]) test(`Quick Open scope: ${event} change retires the captured picker`, async () => {
  const want = { hostID: 'self', ws: 'w1', ctx: 'root:/repo', root: '/repo', ...next };
  const requests = [];
  const p = await overlayPage({ fileList: async (ws, root, { refresh } = {}) => {
    requests.push({ ws, root, refresh });
    return { data: { items: [{ path: `${root}/${ws}.txt` }] } };
  } });
  p.quick.openQuickOpen();
  await flush();
  const oldInput = p.document.activeElement;
  setQuickScope(p, want);
  p.util.bus.emit(event, want.ctx);
  assert.equal(p.ui.dialogOpen(), false);
  assert.equal(oldInput.isConnected, false);
  await flush();

  p.quick.openQuickOpen();
  await flush();
  assert.equal(requests.length, 2, 'reentry starts one read in the new scope');
  assert.deepEqual(requests[1], { ws: want.ws, root: want.root, refresh: false });
  key(p, 'Enter', 'Enter');
  assert.equal(p.opened.length, 1);
  const file = p.opened[0];
  assert.equal(file.hostID, want.hostID);
  assert.equal(file.ws, want.ws);
  assert.equal(file.ctx, want.ctx);
  assert.equal(file.path, `${want.root}/${want.ws}.txt`);
  assert.equal(file.hostID === p.app.hostID && file.ws === p.app.wsId && file.ctx === p.app.ui.ctx, true);
});

test('Quick Open scope: a late answer from the retired workspace cannot paint the new picker', async () => {
  let oldRead;
  const p = await overlayPage({ fileList: (ws, root, { signal } = {}) => {
    if (ws === 'w1') return new Promise((resolve) => { oldRead = { resolve, signal }; });
    return Promise.resolve({ data: { items: [{ path: `${root}/${ws}.txt` }] } });
  } });
  p.quick.openQuickOpen();
  setQuickScope(p, { ws: 'w2', ctx: 'root:/new', root: '/new' });
  p.util.bus.emit('workspace');
  await flush();
  assert.equal(oldRead.signal.aborted, true);
  p.quick.openQuickOpen();
  await flush();
  assert.deepEqual(quickRows(p), ['w2.txt']);
  oldRead.resolve({ data: { items: [{ path: '/repo/late.txt' }] } });
  await flush();
  assert.deepEqual(quickRows(p), ['w2.txt']);
  key(p, 'Enter', 'Enter');
  assert.equal(p.opened.length, 1);
  assert.equal(p.opened[0].ws, 'w2');
  assert.equal(p.opened[0].ctx, 'root:/new');
  assert.equal(p.opened[0].path, '/new/w2.txt');
});

test('Quick Open scope: A to B to A retires cache and inflight ownership together', async () => {
  const aReads = [];
  const p = await overlayPage({ fileList: (ws, root, { signal } = {}) => {
    if (ws === 'w1') return new Promise((resolve) => { aReads.push({ resolve, signal }); });
    return Promise.resolve({ data: { items: [{ path: `${root}/fresh.txt` }] } });
  } });
  p.quick.openQuickOpen();
  setQuickScope(p, { ws: 'w2', ctx: 'root:/other', root: '/other' });
  p.util.bus.emit('workspace');
  await flush();
  assert.equal(aReads[0].signal.aborted, true);
  p.quick.openQuickOpen();
  await flush();
  setQuickScope(p);
  p.util.bus.emit('workspace');
  await flush();
  p.quick.openQuickOpen();
  await flush();
  assert.equal(aReads.length, 2, 'returning to A starts a new active read');

  aReads[0].resolve({ data: { items: [{ path: '/repo/retired.txt' }] } });
  await flush();
  assert.deepEqual(quickRows(p), []);
  p.quick.openQuickOpen();
  await flush();
  assert.equal(aReads.length, 3, 'an explicit refresh retires the initial open');
  assert.equal(aReads[1].signal.aborted, true);
  p.quick.openQuickOpen();
  assert.equal(aReads.length, 3, 'repeat refresh shares the pending refresh');

  // Reopen while A3 is pending. A retired write must not populate the cache.
  escape(p);
  await flush();
  p.quick.openQuickOpen();
  await flush();
  assert.equal(aReads.length, 4, 'the retired answer was not cached');
  aReads[3].resolve({ data: { items: [{ path: '/repo/fresh.txt' }] } });
  await flush();
  assert.deepEqual(quickRows(p), ['fresh.txt']);
  key(p, 'Enter', 'Enter');
  assert.equal(p.opened.length, 1);
  assert.equal(p.opened[0].hostID, 'self');
  assert.equal(p.opened[0].ws, 'w1');
  assert.equal(p.opened[0].ctx, 'root:/repo');
  assert.equal(p.opened[0].path, '/repo/fresh.txt');
});

test('Quick Open refresh: 304 keeps the query, selection and DOM and a later update retains the chosen path', async () => {
  const requests = [];
  const p = await overlayPage({ fileList: async (_ws, root, { refresh, conditional }) => {
    requests.push([refresh, conditional.etag]);
    if (requests.length === 2) return { notModified: true, etag: '"one"' };
    const names = requests.length === 1 ? ['a.go', 'b.go'] : ['0.go', 'a.go', 'b.go'];
    return { data: { items: names.map(name => ({ path: root + '/' + name })) }, etag: '"one"' };
  } });
  p.quick.openQuickOpen();
  await flush();
  const selected = () => p.document.querySelector('.qo-row[aria-selected="true"]');
  key(p, 'ArrowDown', 'ArrowDown');
  const row = selected();
  assert.equal(row.getAttribute('title'), '/repo/b.go');
  p.document.querySelector('.qo-reload').click();
  await flush();
  assert.equal(selected(), row);
  p.document.querySelector('.qo-reload').click();
  await flush();
  assert.deepEqual(requests, [[false, undefined], [true, '"one"'], [true, '"one"']]);
  assert.equal(quickRows(p).length, 3);
  assert.equal(selected().getAttribute('title'), '/repo/b.go');
  key(p, 'Enter', 'Enter');
  assert.equal(p.opened[0].path, '/repo/b.go');
});

test('Quick Open refresh: a late failure cannot replace a successful refresh or leave a stale error', async () => {
  let late, calls = 0;
  const p = await overlayPage({ fileList: () => {
    if (++calls === 1) return new Promise((_, reject) => { late = reject; });
    if (calls === 3) return Promise.reject(new Error('transient'));
    return Promise.resolve({ data: { items: [{ path: '/repo/fresh.txt' }] } });
  } });
  p.quick.openQuickOpen();
  const button = p.document.querySelector('.qo-reload');
  button.click();
  await flush();
  late(new Error('retired'));
  await flush();
  const foot = () => p.document.querySelector('.qo-foot').textContent;
  assert.doesNotMatch(foot(), /失败|正在/);
  button.click(); await flush();
  assert.match(foot(), /失败/);
  button.click(); await flush();
  assert.doesNotMatch(foot(), /失败|正在/);
  assert.deepEqual(quickRows(p), ['fresh.txt']);
});

test('Quick Open scope: a changed root set under the same context retires a pending picker', async () => {
  const p = await overlayPage();
  p.quick.openQuickOpen();
  await flush();
  p.util.bus.emit('workspace-updated');
  assert.equal(p.ui.dialogOpen(), true);
  p.app.roots = ['/replacement'];
  p.util.bus.emit('workspace-updated');
  assert.equal(p.ui.dialogOpen(), false);
});

test('Quick Open scope: retirement restores focus only when the picker owns it', async () => {
  const p = await overlayPage();
  p.quick.openQuickOpen();
  await flush();
  setQuickScope(p, { ctx: 'root:/other', root: '/other' });
  p.util.bus.emit('context', p.app.ui.ctx);
  await flush();
  assert.equal(p.document.activeElement === p.terminal, true, 'a focused picker returns its opener');

  p.quick.openQuickOpen();
  await flush();
  const oldInput = p.document.activeElement;
  const successorInput = p.util.h('input', { 'aria-label': 'successor field' });
  const successor = p.ui.modal({ title: 'successor', body: successorInput });
  assert.equal(p.document.activeElement === successorInput, true);
  setQuickScope(p, { ctx: 'root:/third', root: '/third' });
  p.util.bus.emit('context', p.app.ui.ctx);
  await flush();
  assert.equal(oldInput.isConnected, false);
  assert.equal(successorInput.isConnected, true);
  assert.equal(p.ui.dialogOpen(), true);
  assert.equal(p.document.activeElement === successorInput, true, 'a lower picker cannot steal the successor focus');
  escape(p);
  assert.equal(await successor, null);
});

test('K02: async successor modal captures the logically replaced original opener', async () => {
  const p = await overlayPage();
  let pending;
  p.commands.register('successor', { title: 'successor', run: async () => {
    await Promise.resolve();
    pending = p.ui.modal({ title: 'successor', body: p.util.h('input') });
  } });
  p.palette.openPalette('commands', 'successor');
  const replacement = p.util.h('textarea');
  p.terminal.closest('[data-id]').remove();
  p.document.body.append(p.util.h('div.xterm', { 'data-id': 'terminal-fixture' }, replacement));
  key(p, 'Enter', 'Enter');
  await flush();
  assert.equal(p.document.activeElement.closest('.dialog') !== null, true);
  escape(p);
  assert.equal(await pending, null);
  assert.equal(p.document.activeElement === replacement, true);
});

test('K02: command navigation and successor modal handoff retain the destination focus', async () => {
  const p = await overlayPage();
  p.commands.register('navigate', { title: 'navigate', run: async () => { await Promise.resolve(); p.destination.focus(); } });
  p.palette.openPalette('commands', 'navigate');
  key(p, 'Enter', 'Enter');
  await flush();
  assert.equal(p.document.activeElement === p.destination, true);
  p.terminal.focus();
  let pending;
  p.commands.register('handoff', { title: 'handoff', run: () => {
    pending = p.ui.modal({ title: 'handoff', buttons: [{ label: 'go', primary: true, onClick: ctl => {
      ctl.close('chosen', { restoreFocus: false });
      p.destination.focus();
    } }] });
  } });
  p.palette.openPalette('commands', 'handoff');
  key(p, 'Enter', 'Enter');
  p.document.activeElement.click();
  assert.equal(await pending, 'chosen');
  await flush();
  assert.equal(p.document.activeElement === p.destination, true);
});

test('K04: closeDialogs cancels a multilayer modal stack from top to bottom', async () => {
  const p = await overlayPage();
  const order = [];
  const one = p.ui.modal({ title: 'one', body: p.util.h('input') }).then(value => { order.push('one'); return value; });
  const two = p.ui.modal({ title: 'two', body: p.util.h('input') }).then(value => { order.push('two'); return value; });
  const three = p.ui.modal({ title: 'three', body: p.util.h('input') }).then(value => { order.push('three'); return value; });
  assert.doesNotThrow(() => p.ui.closeDialogs());
  assert.deepEqual(await Promise.all([one, two, three]), [null, null, null]);
  assert.deepEqual(order, ['three', 'two', 'one']);
  assert.equal(p.ui.dialogOpen(), false);
  assert.equal(p.document.querySelectorAll('.backdrop').length, 0);
  assert.equal(p.document.activeElement === p.terminal, true);
  p.ui.closeDialogs();
});

test('K01/K04: a successor modal owns shortcuts above palette; closing all removes both', async () => {
  const p = await overlayPage();
  terminalCommands(p);
  p.palette.openPalette('commands');
  const input = p.document.activeElement;
  const pending = p.ui.modal({ title: 'above palette', body: p.util.h('input') });
  assert.equal(p.window.loom.command('closeTab'), true);
  assert.equal(p.palette.paletteOpen(), true, 'native close cannot close the covered palette');
  assert.deepEqual(p.calls, []);
  escape(p);
  assert.equal(await pending, null);
  assert.equal(p.document.activeElement === input, true);
  p.ui.modal({ title: 'above palette again', body: p.util.h('input') });
  p.ui.closeDialogs();
  assert.equal(p.palette.paletteOpen(), false);
  assert.equal(p.ui.dialogOpen(), false);
  assert.equal(p.document.activeElement === p.terminal, true);
});

test('K04: closeDialogs reuses ctl.close while submission is pending, without late/background delivery', async () => {
  const p = await overlayPage();
  let finish;
  const late = [];
  const pending = p.ui.modal({ title: 'pending', body: p.util.h('input'),
    buttons: [{ label: 'save', primary: true, onClick: () => new Promise(resolve => { finish = resolve; }) }],
    onLate: (...args) => late.push(args) });
  p.document.querySelector('.btn.primary').click();
  key(p, 'Escape', 'Escape');
  assert.equal(p.ui.dialogOpen(), true, 'Esc cannot cancel in-flight work');
  p.ui.closeDialogs();
  assert.equal(await pending, null);
  assert.equal(p.ui.backgroundJobs().length, 0);
  finish('saved');
  await flush();
  assert.deepEqual(late, []);
  assert.equal(p.ui.dialogOpen(), false);
  assert.equal(p.document.activeElement === p.terminal, true);
});

test('K04: existing background work keeps its onLate result when shown dialogs close', async () => {
  const p = await overlayPage();
  let finish;
  const late = [];
  const pending = p.ui.modal({ title: 'background job', buttons: [{ label: 'save', primary: true,
    onClick: () => new Promise(resolve => { finish = resolve; }) }], onLate: (value, info) => late.push({ value, background: info.background }) });
  p.document.querySelector('.btn.primary').click();
  p.document.querySelector('.dlg-close').click();
  assert.equal(await pending, null);
  assert.equal(p.ui.backgroundJobs().length, 1);
  const shown = p.ui.modal({ title: 'another modal' });
  p.ui.closeDialogs();
  assert.equal(await shown, null);
  assert.equal(p.ui.backgroundJobs().length, 1);
  finish('saved');
  await flush();
  assert.deepEqual(late, [{ value: 'saved', background: true }]);
  assert.equal(p.ui.backgroundJobs().length, 0);
});

test('K05: Enter cannot start the same async modal action again while it is pending', async () => {
  const p = await overlayPage();
  let finish, submissions = 0;
  const input = p.util.h('input');
  const pending = p.ui.modal({ title: 'save once', body: input, buttons: [
    { label: 'cancel', value: null },
    { label: 'save', primary: true, onClick: () => {
      submissions++;
      return new Promise(resolve => { finish = resolve; });
    } },
  ] });
  key(p, 'Enter', 'Enter');
  key(p, 'Enter', 'Enter');
  assert.equal(submissions, 1, 'a second Enter must not issue a second save');
  p.document.querySelector('footer .btn:not(.primary)').click();
  assert.equal(p.ui.dialogOpen(), true, 'the ordinary cancel button stays blocked too');
  finish('saved');
  assert.equal(await pending, 'saved');
  assert.equal(p.document.activeElement === p.terminal, true);
});

test('K05: forward Tab re-enters a modal after its focused control is removed', async () => {
  const p = await overlayPage();
  const transient = p.util.h('input');
  const pending = p.ui.modal({ title: 'dynamic controls', body: transient, buttons: [{ label: 'go', primary: true }] });
  assert.equal(p.document.activeElement === transient, true);
  transient.remove();
  assert.equal(p.document.activeElement === p.document.body, true, 'the removed control leaves no focused dialog item');
  const tab = key(p, 'Tab', 'Tab');
  assert.equal(tab.defaultPrevented, true);
  assert.equal(p.document.activeElement === p.document.querySelector('.dlg-close'), true, 'the first available dialog control receives focus');
  escape(p);
  assert.equal(await pending, null);
});

test('K06: Tab leaves a roving tree through the modal boundary, skipping its pointer-only action', async () => {
  const p = await overlayPage();
  const { h } = p.util;
  // jsonTree() uses this structure: the active row is a tab stop, while its
  // visible .dv-more button is reached by pointer or the row's context-menu key.
  const more = h('button', { type: 'button', tabindex: '-1' }, '复制值或路径');
  const row = h('div', { role: 'treeitem', tabindex: '0' }, 'JSON node', more);
  const pending = p.ui.modal({ title: 'JSON', body: h('div', { role: 'tree' }, row) });
  const close = p.document.querySelector('.dlg-close');
  row.focus();
  const forward = key(p, 'Tab', 'Tab');
  assert.equal(forward.defaultPrevented, true, 'Tab must wrap from the last sequential target');
  assert.equal(p.document.activeElement === close, true);
  const backward = key(p, 'Tab', 'Tab', { shiftKey: true });
  assert.equal(backward.defaultPrevented, true);
  assert.equal(p.document.activeElement === row, true, 'Shift+Tab must return to the active tree row');
  more.focus();
  assert.equal(p.document.activeElement === more, true, 'the action remains programmatically focusable');
  escape(p);
  assert.equal(await pending, null);
  assert.equal(p.document.activeElement === p.terminal, true);
});

test('K06: initial focus and reverse Tab skip explicit negative tabindex on native controls', async () => {
  const p = await overlayPage();
  const { h } = p.util;
  const excluded = [h('input', { tabindex: '-1' }), h('button', { tabindex: '-2' }, 'pointer action'),
    h('a', { href: '#detail', tabindex: '-1' }, 'detail'), h('select', { tabindex: '-1' }), h('textarea', { tabindex: '-1' })];
  const usable = h('input', { 'aria-label': 'editable field', tabindex: '0' });
  const pending = p.ui.modal({ title: 'Explicit tab order', body: h('div', excluded[0], usable, excluded.slice(1)) });
  assert.equal(p.document.activeElement === usable, true, 'initial focus must choose a sequential field');
  p.document.querySelector('.dlg-close').focus();
  assert.equal(key(p, 'Tab', 'Tab', { shiftKey: true }).defaultPrevented, true);
  assert.equal(p.document.activeElement === usable, true, 'reverse wrap must skip negative native controls');
  escape(p);
  assert.equal(await pending, null);
});

test('K06: closing a modal still restores a replaced negative-tabindex opener by logical identity', async () => {
  const p = await overlayPage();
  const { h } = p.util;
  const holder = () => h('div', { 'data-key': 'row' }, h('button', { tabindex: '-1' }, 'more'), h('button', 'next'));
  const before = holder();
  p.document.body.append(before);
  before.querySelector('button').focus();
  const pending = p.ui.modal({ title: 'Details', body: h('p', 'Read-only details') });
  before.remove();
  const after = holder();
  p.document.body.append(after);
  escape(p);
  assert.equal(await pending, null);
  assert.equal(p.document.activeElement === after.querySelector('button'), true, 'restoration keeps programmatic targets in the logical index');
});

test('K05: real Agent picker skips the first unsupported disabled engine', async () => {
  const p = await overlayPage();
  const pending = p.interrupt.openInterruptPicker();
  await flush();
  const inputs = p.document.querySelectorAll('.dialog input');
  assert.equal(inputs[0].disabled, true);
  assert.equal(inputs[1].disabled, false);
  assert.equal(p.document.activeElement === inputs[1], true);
  escape(p);
  await pending;
});

test('K05: initial focus and trap skip disabled, hidden and invisible controls of every form type', async () => {
  const p = await overlayPage();
  const { h } = p.util;
  const usable = h('select');
  const body = h('div', h('input', { disabled: true }), h('select', { disabled: true, tabindex: '0' }),
    h('textarea', { disabled: true }), h('input', { type: 'hidden' }), h('div', { hidden: true }, h('input')),
    h('div', { style: { display: 'none' } }, h('input')), h('input', { style: { visibility: 'hidden' } }),
    h('fieldset', { disabled: true }, h('input')), usable);
  const pending = p.ui.modal({ title: 'filter controls', body, buttons: [{ label: 'go', primary: true }] });
  assert.equal(p.document.activeElement === usable, true);
  const close = p.document.querySelector('.dlg-close');
  const primary = p.document.querySelector('.btn.primary');
  primary.focus();
  assert.equal(key(p, 'Tab', 'Tab').defaultPrevented, true);
  assert.equal(p.document.activeElement === close, true);
  assert.equal(key(p, 'Tab', 'Tab', { shiftKey: true }).defaultPrevented, true);
  assert.equal(p.document.activeElement === primary, true);
  escape(p);
  await pending;
});

test('K05: all disabled body controls use the primary or available close button', async () => {
  const p = await overlayPage();
  const { h } = p.util;
  for (const disableFooter of [false, true]) {
    const pending = p.ui.modal({ title: 'all disabled', body: h('div', h('input', { disabled: true }), h('textarea', { disabled: true })),
      buttons: [{ label: 'go', primary: true }], init: ctl => { ctl.box.querySelector('.btn.primary').disabled = disableFooter; } });
    const expected = p.document.querySelector(disableFooter ? '.dlg-close' : '.btn.primary');
    assert.equal(p.document.activeElement === expected, true);
    if (disableFooter) {
      assert.equal(key(p, 'Tab', 'Tab').defaultPrevented, true);
      assert.equal(p.document.activeElement === expected, true, 'single available control traps forward Tab');
      assert.equal(key(p, 'Tab', 'Tab', { shiftKey: true }).defaultPrevented, true);
    }
    escape(p);
    await pending;
  }
});

test('control/K05: danger confirmation keeps the safe button; explicit primary and first field priorities remain', async () => {
  const p = await overlayPage();
  const danger = p.ui.confirmDialog('delete', 'message', { danger: true });
  assert.equal(p.document.activeElement.textContent, '取消');
  p.document.activeElement.click();
  assert.equal(await danger, false);
  const primary = p.ui.modal({ title: 'explicit primary', buttons: [{ label: 'safe' }, { label: 'primary danger', primary: true, danger: true }] });
  assert.equal(p.document.activeElement.textContent, 'primary danger');
  escape(p);
  await primary;
  const input = p.util.h('input');
  const form = p.ui.modal({ title: 'first field', body: input, buttons: [{ label: 'submit', primary: true, value: 'submitted' }] });
  assert.equal(p.document.activeElement === input, true);
  key(p, 'Enter', 'Enter');
  assert.equal(await form, 'submitted');
  assert.equal(p.document.activeElement === p.terminal, true);
});

test('UX-25: contextMenu blur and outside click close without stealing focus from editor or native panes', async () => {
  const p = await overlayPage();
  const { h } = p.util;
  const anchor = h('button', { type: 'button', 'aria-expanded': 'false' }, 'more');
  const editorFrame = h('iframe', { 'aria-label': 'editor' });
  p.document.body.append(anchor, editorFrame);

  // 1. Window blur after focus moved to an iframe (VS Code editor) keeps iframe focus.
  p.terminal.focus();
  let terminalFocuses = 0;
  p.terminal.addEventListener('focusin', () => terminalFocuses++);
  p.ui.contextMenu(10, 10, [{ label: 'item 1', onClick: () => {} }], { anchor });
  assert.equal(p.ui.menuOpen(), true);
  assert.equal(anchor.getAttribute('aria-expanded'), 'true');
  editorFrame.focus();
  p.dispatch(p.window, 'blur');
  await new Promise(resolve => setTimeout(resolve, 0));
  assert.equal(p.ui.menuOpen(), false);
  assert.equal(anchor.getAttribute('aria-expanded'), 'false');
  assert.equal(p.document.activeElement === editorFrame, true, 'blur into editor iframe keeps editor focus');
  assert.equal(terminalFocuses, 0, 'blur never bounces focus back to the previous terminal');

  // 2. WKWebView / OS window blur where document.activeElement stays inside the menu.
  p.terminal.focus();
  terminalFocuses = 0;
  const wkMenu = p.ui.contextMenu(10, 10, [{ label: 'item 1', onClick: () => {} }], { anchor });
  assert.equal(wkMenu.contains(p.document.activeElement), true);
  p.dispatch(p.window, 'blur');
  await new Promise(resolve => setTimeout(resolve, 0));
  assert.equal(p.ui.menuOpen(), false);
  assert.equal(anchor.getAttribute('aria-expanded'), 'false');
  assert.equal(terminalFocuses, 0, 'OS window blur does not restore focus to the previous terminal');

  // A deferred blur can only dismiss its own menu, never the next action.
  p.ui.contextMenu(10, 10, [{ label: 'first' }], { anchor });
  p.dispatch(p.window, 'blur');
  const next = p.ui.contextMenu(20, 20, [{ label: 'next' }], { anchor });
  await new Promise(resolve => setTimeout(resolve, 0));
  assert.equal(p.ui.menuOpen(), true);
  assert.equal(next.contains(p.document.activeElement), true);
  p.ui.closeMenu();

  // 3. Outside click closes without restoring focus to the previous terminal.
  p.terminal.focus();
  terminalFocuses = 0;
  p.ui.contextMenu(10, 10, [{ label: 'item 1', onClick: () => {} }], { anchor });
  p.dispatch(p.destination, 'mousedown');
  p.destination.focus();
  assert.equal(p.ui.menuOpen(), false);
  assert.equal(anchor.getAttribute('aria-expanded'), 'false');
  assert.equal(p.document.activeElement === p.destination, true);
  assert.equal(terminalFocuses, 0, 'outside mousedown never steals focus back to opener');

  // 4. Programmatic closeMenu() (workspace/host switch) also suppresses focus theft.
  p.terminal.focus();
  terminalFocuses = 0;
  p.ui.contextMenu(10, 10, [{ label: 'item 1', onClick: () => {} }], { anchor });
  p.destination.focus();
  p.ui.closeMenu();
  assert.equal(p.ui.menuOpen(), false);
  assert.equal(anchor.getAttribute('aria-expanded'), 'false');
  assert.equal(p.document.activeElement === p.destination, true);
  assert.equal(terminalFocuses, 0);
});

test('UX-25: contextMenu Escape, action, dialog handoff, and replace preserve opener return without focus bounce', async () => {
  const p = await overlayPage();
  const { h } = p.util;
  const anchor1 = h('button', { type: 'button' }, 'menu-1');
  const anchor2 = h('button', { type: 'button' }, 'menu-2');
  p.document.body.append(anchor1, anchor2);

  // 1. Escape returns focus to the opener.
  p.terminal.focus();
  p.ui.contextMenu(10, 10, [{ label: 'first', onClick: () => {} }], { anchor: anchor1 });
  escape(p);
  assert.equal(p.ui.menuOpen(), false);
  assert.equal(anchor1.getAttribute('aria-expanded'), 'false');
  assert.equal(p.document.activeElement === p.terminal, true);

  // 2. Menu item action returns focus to the opener.
  let clicked = 0;
  p.ui.contextMenu(10, 10, [{ label: 'run', onClick: () => { clicked++; } }], { anchor: anchor1 });
  p.document.activeElement.onclick();
  assert.equal(clicked, 1);
  assert.equal(p.ui.menuOpen(), false);
  assert.equal(p.document.activeElement === p.terminal, true);

  // 3. keep: true dialog handoff with custom reason ('codex-context') returns opener before modal captures it.
  let modalPending;
  p.ui.contextMenu(10, 10, [{
    label: 'open dialog',
    keep: true,
    onClick: () => {
      p.ui.closeMenu('codex-context');
      modalPending = p.ui.modal({ title: 'handoff', body: h('input') });
    },
  }], { anchor: anchor1 });
  p.document.activeElement.onclick();
  assert.equal(p.ui.menuOpen(), false);
  assert.equal(p.ui.dialogOpen(), true);
  escape(p);
  assert.equal(await modalPending, null);
  assert.equal(p.document.activeElement === p.terminal, true, 'dialog opened from keep:true menu restores original opener');

  // 4. Replacing an open menu carries its original opener without bouncing focus onto prev.
  p.terminal.focus();
  let focusBounces = 0;
  p.terminal.addEventListener('focusin', () => focusBounces++);
  const firstMenu = p.ui.contextMenu(10, 10, [{ label: 'm1', onClick: () => {} }], { anchor: anchor1 });
  assert.equal(firstMenu.contains(p.document.activeElement), true);
  const secondMenu = p.ui.contextMenu(20, 20, [{ label: 'm2', onClick: () => {} }], { anchor: anchor2 });
  assert.equal(anchor1.getAttribute('aria-expanded'), 'false');
  assert.equal(anchor2.getAttribute('aria-expanded'), 'true');
  assert.equal(focusBounces, 0, 'closeMenu("replace") does not bounce focusin onto the previous opener');
  assert.equal(secondMenu.contains(p.document.activeElement), true);
  escape(p);
  assert.equal(p.ui.menuOpen(), false);
  assert.equal(anchor2.getAttribute('aria-expanded'), 'false');
  assert.equal(p.document.activeElement === p.terminal, true, 'Escape on replacement menu still restores original opener');
});
