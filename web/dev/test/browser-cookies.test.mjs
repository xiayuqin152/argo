// U142: the Settings › 浏览器 third-party cookie row. The Mac shell owns the
// state; the page shows exactly what the shell pushed and only asks to change it.
// node --test web/dev/test/*.test.mjs
import test from 'node:test';
import assert from 'node:assert/strict';
import { cookieState, cookieRow, cookieRowModels, askCookies, setThirdPartyCookies } from '../../js/browser-cookies.js';

const A = 'aaaaaaaa-0000-4000-8000-000000000001';
const B = 'bbbbbbbb-0000-4000-8000-000000000002';

test('state comes from window.loomNative.browserCookies[hostID] and nothing else', () => {
  assert.equal(cookieState({}, A), null, 'no shell state: no row');
  assert.equal(cookieState(null, A), null);
  assert.equal(cookieState({ browserCookies: null }, A), null);
  assert.equal(cookieState({ browserCookies: {} }, A), null, 'no state for this host');
  assert.equal(cookieState({ browserCookies: { [A]: { allowThirdParty: 'true', status: 'applied' } } }, A), null, 'a string is not a boolean');
  assert.equal(cookieState({ browserCookies: { [A]: { allowThirdParty: true } } }, A), null, 'no status');
  assert.equal(cookieState({ browserCookies: { [A]: { allowThirdParty: true, status: 'maybe' } } }, A), null, 'unknown status');
  assert.deepEqual(cookieState({ browserCookies: { [A]: { allowThirdParty: true, status: 'applied', extra: 1 } } }, A), { allowThirdParty: true, status: 'applied' });
  assert.deepEqual(cookieState({ browserCookies: { [A]: { allowThirdParty: false, status: 'failed' } } }, A), { allowThirdParty: false, status: 'failed' });
});

test('each host has its own state: one host\'s state is never another\'s', () => {
  const native = { browserCookies: { [A]: { allowThirdParty: true, status: 'applied' }, [B]: { allowThirdParty: false, status: 'applied' } } };
  assert.deepEqual(cookieState(native, A), { allowThirdParty: true, status: 'applied' });
  assert.deepEqual(cookieState(native, B), { allowThirdParty: false, status: 'applied' });
  assert.equal(cookieState(native, 'cccccccc-0000-4000-8000-000000000003'), null, 'a host the shell has no browser for shows nothing, not the first host\'s state');
  assert.deepEqual(cookieState({ ...native, hostID: B }), { allowThirdParty: false, status: 'applied' }, 'the page host is the default');
});

test('allow and delivered: on, enabled, says it matches Chrome', () => {
  const row = cookieRow({ allowThirdParty: true, status: 'applied' });
  assert.equal(row.on, true);
  assert.equal(row.disabled, false);
  assert.match(row.hint, /和 Chrome 一致/);
  assert.match(row.hint, /刷新/);
});

test('block: off, enabled, says it is Safari-like and names the symptom', () => {
  const row = cookieRow({ allowThirdParty: false, status: 'applied' });
  assert.equal(row.on, false);
  assert.equal(row.disabled, false);
  assert.match(row.hint, /Safari/);
  assert.match(row.hint, /第三方 Cookie 被阻止/);
  assert.doesNotMatch(row.hint, /没能确认/);
});

test('allow that WebKit cannot deliver shows off and disabled, with the reason', () => {
  const unsupported = cookieRow({ allowThirdParty: true, status: 'unsupported' });
  assert.equal(unsupported.on, false, 'never shows on while the store still blocks');
  assert.equal(unsupported.disabled, true);
  assert.match(unsupported.hint, /没有提供放开的开关/);
  const failed = cookieRow({ allowThirdParty: true, status: 'failed' });
  assert.equal(failed.on, false);
  assert.equal(failed.disabled, true);
  assert.match(failed.hint, /没有生效/);
  for (const row of [unsupported, failed]) assert.match(row.hint, /系统浏览器/);
});

test('block that WebKit did not confirm is still switchable and says so', () => {
  const row = cookieRow({ allowThirdParty: false, status: 'failed' });
  assert.equal(row.disabled, false);
  assert.match(row.hint, /没能确认/);
});

test('a click posts one browserCookies message with a boolean, naming the host', () => {
  const sent = [];
  globalThis.window = { webkit: { messageHandlers: { loom: { postMessage: (m) => sent.push(m) } } }, loomNative: { hostID: A } };
  try {
    setThirdPartyCookies(false, A);
    setThirdPartyCookies(true, B);
    setThirdPartyCookies('yes', B);
  } finally {
    delete globalThis.window;
  }
  assert.deepEqual(sent, [
    { hostID: A, type: 'browserCookies', allowThirdParty: false },
    { hostID: B, type: 'browserCookies', allowThirdParty: true },
    { hostID: B, type: 'browserCookies', allowThirdParty: true },
  ]);
});

test('the settings rows: one per host with a state, named when there are several, each asking for its own host', () => {
  const native = { browserCookies: { [A]: { allowThirdParty: true, status: 'applied' }, [B]: { allowThirdParty: true, status: 'unsupported' } } };
  const sent = [];
  globalThis.window = { webkit: { messageHandlers: { loom: { postMessage: (m) => sent.push(m) } } }, loomNative: { hostID: A } };
  try {
    const one = cookieRowModels([{ id: A, name: '本地' }], native);
    assert.equal(one.length, 1);
    assert.equal(one[0].label, '允许第三方 Cookie', 'one host: the row is unchanged');
    const views = [{ id: A, name: '本地' }, { id: B, name: 'SG 远程' }, { id: 'cccccccc-0000-4000-8000-000000000003', name: '没有浏览器' }];
    const rows = cookieRowModels(views, native);
    assert.equal(rows.length, 2, 'a host the shell reported nothing for has no row');
    assert.deepEqual(rows.map((r) => r.label), ['允许第三方 Cookie · 本地', '允许第三方 Cookie · SG 远程']);
    assert.deepEqual(rows.map((r) => r.hostID), [A, B]);
    assert.equal(rows[0].on, true);
    assert.equal(rows[1].disabled, true, 'B\'s store cannot deliver: its row is disabled, A\'s is not');
    assert.equal(rows[0].disabled, false);
    askCookies(rows[1]);
    assert.deepEqual(sent, [], 'a disabled row asks for nothing');
    askCookies(rows[0]);
    assert.deepEqual(sent, [{ hostID: A, type: 'browserCookies', allowThirdParty: false }], 'the first row asks for the first host only');
  } finally {
    delete globalThis.window;
  }
});
