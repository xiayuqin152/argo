import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';

function fixture({ managed = true } = {}) {
  const source = fs.readFileSync(new URL('../../js/delivery.js', import.meta.url), 'utf8');
  const reports = [], writes = [], map = new Map();
  const composer = { ta: { value: '' } };
  const sandbox = {
    app: { terms: new Map([['terminal-a', {}]]) },
    activeHostID: () => 'self',
    composers: new Map([['terminal-a', composer]]),
    draftOf: () => map.get('run-a'),
    runOfTerm: () => managed ? 'run-a' : '',
    draftsNow: () => ({ key: 'drafts', map }),
    cutReferences: () => [],
    paneOf: () => ({ ws: 'workspace-a' }),
    localStore: {}, markDraft: () => {},
    M: { setDraft: (...args) => { writes.push(args); } },
    bus: { emit: (event) => { if (event === 'composer-draft') reports.push([...sandbox.current()]); } },
  };
  const presence = source.slice(source.indexOf('export const composerDraftTerminals ='), source.indexOf('// The references already cut'));
  const save = source.slice(source.indexOf('function saveDraft('), source.indexOf("window.addEventListener('pagehide'"));
  vm.runInNewContext(presence.replace('export const', 'const') + '\n' + save + '\nthis.current = composerDraftTerminals; this.save = saveDraft;', sandbox);
  return { composer, reports, writes, current: sandbox.current, save: sandbox.save };
}

test('clearing a live composer publishes presence even before its draft was persisted', () => {
  const f = fixture();
  f.composer.ta.value = 'send this question';
  assert.deepEqual([...f.current()], ['terminal-a']);
  // The input event has already reported presence; sending clears the live
  // field before the delayed persistence callback has saved the text.
  f.composer.ta.value = '';
  f.save('terminal-a', '');
  assert.deepEqual(f.writes, [], 'the persisted draft is already empty');
  assert.deepEqual(f.reports, [[]], 'the relay must observe the cleared field');
});

test('a hand-started CLI composer publishes clearing without a managed run store', () => {
  const f = fixture({ managed: false });
  f.save('terminal-a', '');
  assert.deepEqual(f.writes, []);
  assert.deepEqual(f.reports, [[]]);
});
