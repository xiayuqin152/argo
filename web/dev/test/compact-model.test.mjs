// FT7-02: when the usage popover offers 「现在压缩」 and which command it sends.
import test from 'node:test';
import assert from 'node:assert/strict';
import { compactCommand, unmanagedCompactCommand } from '../../js/compact-model.js';

const full = { context: 172000, window: 200000, percent: 86 };
const card = (over) => ({ engine: 'claude', state: 'done', stateStartedAt: new Date().toISOString(), usage: full, ...over });
const send = '/compact';

test('compactCommand: idle Claude 系 / Codex in the warn zone only', () => {
  const cases = [
    ['claude done', card(), send],
    ['claude idle (no state time)', card({ stateStartedAt: '' }), send],
    ['level from Argo, percent unknown', card({ usage: { level: 1 } }), send],
    // Unknown window stays a manual action on the fixed input-size estimate.
    ['claude window unknown over 20万', card({ usage: { context: 250000, window: 0, percent: -1, level: 1 } }), send],
    ['claude window unknown over 50万', card({ usage: { context: 600000, window: 0, percent: -1, level: 2 } }), send],
    ['claude window unknown fallback without level', card({ usage: { context: 200000, window: 0, percent: -1 } }), send],
    ['claude window unknown under 20万', card({ usage: { context: 199999, window: 0, percent: -1, level: 0 } }), ''],
    // BG282-01: since FT118-02 loomd pastes it into Codex's TUI.
    ['codex done', card({ engine: 'codex' }), send],
    ['codex working', card({ engine: 'codex', state: 'working' }), ''],
    ['other CLI', card({ engine: 'other' }), ''],
    ['unknown engine', card({ engine: '' }), ''],
    ['working', card({ state: 'working' }), ''],
    ['waiting', card({ state: 'waiting' }), ''],
    ['error', card({ state: 'error' }), ''],
    ['interrupted', card({ interrupted: true }), ''],
    ['80% is not over 80', card({ usage: { ...full, percent: 80, context: 160000 } }), ''],
    ['no usage yet', card({ usage: null }), ''],
    ['no card', null, ''],
  ];
  for (const [name, c, want] of cases) assert.equal(compactCommand(c), want, name);
});

// A CLI started by hand in a terminal: `terminal.unmanaged` from loomd.
const hand = (over) => ({ engine: 'codex', session: { engine: 'codex', id: 's1' }, state: 'done', usage: full, ...over });

test('unmanagedCompactCommand: finished turn, bound session, high context only', () => {
  const cases = [
    ['codex done, 86%', hand(), send],
    ['claude done, window unknown but over the line', hand({ engine: 'claude', usage: { level: 1, context: 250000, window: 0, percent: -1 } }), send],
    ['claude done, window unknown and calm', hand({ engine: 'claude', usage: { level: 0, context: 90000, window: 0, percent: -1 } }), ''],
    ['no native session proving the accounting', hand({ session: undefined }), ''],
    ['working', hand({ state: 'working' }), ''],
    ['waiting', hand({ state: 'waiting' }), ''],
    ['error (retry state, not a finished turn)', hand({ state: 'error' }), ''],
    ['no signal yet', hand({ state: '' }), ''],
    ['open question', hand({ ask: { kind: 'question', text: '?' } }), ''],
    ['80% is not over 80', hand({ usage: { ...full, percent: 80, context: 160000 } }), ''],
    ['no usage yet', hand({ usage: undefined }), ''],
    ['CLI without a verified command', hand({ engine: 'gemini' }), ''],
    ['no CLI recognised', null, ''],
  ];
  for (const [name, u, want] of cases) assert.equal(unmanagedCompactCommand(u), want, name);
});
