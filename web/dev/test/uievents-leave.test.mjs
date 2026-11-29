// web/js/uievents.js (FT23-01 on the window socket): 「我先走了」 is a
// {type:"leave"} on the ui feed; while away no presence is sent, and a ui
// subscription that (re)opens says leave again (a restarted loomd forgot).
import test from 'node:test';
import assert from 'node:assert/strict';
import { pageEvents } from './events-harness.mjs';
import { HostScopedSet } from '../../js/host-client.js';

function page() {
  const theme = { type: 'theme', known: true, appearance: 'dark', id: 'argo-dark', name: 'Argo Dark' };
  const globals = {
    HostScopedSet,
    effectiveAppearance: () => theme.appearance, currentScheme: () => theme,
    previewKind: () => '', previewArtifact: () => {}, api: {}, app: {}, contextOf: () => null, contextRoots: () => [],
    notify: () => {}, within: () => false, shouldReportPresent: () => true, PRESENT_EVERY: 30000,
    document: { visibilityState: 'visible', hasFocus: () => true, addEventListener: () => {} },
    setInterval: () => 0,
  };
  const p = pageEvents([{ file: 'health-warnings.js', names: ['healthWarnings'] },
    { file: 'uievents.js', names: ['connectUiEvents', 'reportLeave', 'reportBack'] }], { globals });
  const sentTypes = () => p.sock().sent.filter((m) => m.src === 'ui' && m.data).map((m) => {
    if (m.data.type === 'theme') assert.deepEqual(JSON.parse(JSON.stringify(m.data)), theme);
    return m.data.type;
  });
  return { ...p, sentTypes };
}

test('leave goes on the ui feed, and no presence follows until the user is back', () => {
  const p = page();
  p.connectUiEvents('w1', {});
  p.sock().up();
  p.reportLeave();
  p.reportBack();
  assert.deepEqual(p.sentTypes(), ['present', 'theme', 'leave', 'present']);
  assert.ok(p.sock().sent.filter((m) => m.data).every((m) => m.ws === 'w1'), 'tagged with the subscribed workspace');
});

test('a ui subscription that reopens while away says leave again, never present', () => {
  const p = page();
  p.connectUiEvents('w1', {});
  p.reportLeave(); // the socket is not open yet: nothing can be sent
  assert.deepEqual(p.sentTypes(), []);
  p.sock().up();
  assert.deepEqual(p.sentTypes(), ['leave', 'theme'], 'the first open says it');
  p.sock().sent.length = 0;
  p.sock().down();
  p.sock().up();
  assert.deepEqual(p.sentTypes(), ['leave', 'theme'], 'a reconnect says it again');
  p.sock().sent.length = 0;
  p.connectUiEvents('w2', {}); // switching workspace subscribes again
  assert.deepEqual(p.sentTypes(), ['leave', 'theme']);
});

// FT16-01: health frames ride the ui feed; an older seq is dropped, and a
// subscription that reopens (loomd restarted: seq starts over) is a new series.
test('health frames on the ui feed keep the newest seq of the current subscription', () => {
  const p = page();
  const names = () => p.healthWarnings().map((w) => w.message);
  p.connectUiEvents('w1', {});
  p.sock().up();
  p.frame('ui', 'w1', { type: 'health', seq: 5, warnings: [{ component: 'notify', message: '连续失败' }] });
  p.frame('ui', 'w1', { type: 'health', seq: 3, warnings: [] });
  assert.deepEqual(names(), ['连续失败'], 'an older frame is dropped');
  p.sock().down();
  p.sock().up();
  p.frame('ui', 'w1', { type: 'health', seq: 0, warnings: [] });
  assert.deepEqual(names(), [], 'the reopened subscription starts a new series');
});
