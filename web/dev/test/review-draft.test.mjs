import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { resolveNoteTarget } from '../../js/review-format.js';

const filename = new URL('../../js/review.js', import.meta.url).pathname;
const original = fs.readFileSync(filename, 'utf8');
function setup({ alive = true, draftOK = true } = {}) {
  const calls = [];
  const noop = () => {};
  const sandbox = {
    document: { querySelector: () => null, querySelectorAll: () => [], head: { append: noop } },
    app: { terms: new Map([['t1', { agent: { run: 'r1' }, alive }]]), agents: new Map([['r1', { terminal: 't1' }]]), ui: {}, ws: { roots: [] } },
    F: { resolveNoteTarget },
    draftInsert: (terminal, text) => { calls.push(['draft', terminal, text]); return draftOK; },
    focusTerminal: (terminal) => calls.push(['focus', terminal]),
    deliver: () => { throw new Error('unsent drafts must never call terminal delivery'); },
    bus: { on: noop }, drawerExtras: [], drawerSections: [], endedExtras: [], paneChips: [],
    h: () => ({}),
  };
  for (const line of original.match(/^import .*$/gm) || []) {
    for (const part of line.match(/\{([^}]+)\}/)?.[1].split(',') || []) {
      const name = part.trim().split(/\s+as\s+/).at(-1);
      if (!(name in sandbox)) sandbox[name] = noop;
    }
  }
  vm.runInNewContext(original.replace(/^import .*$/gm, '').replace(/^export /gm, ''), sandbox, { filename });
  return { calls, put: sandbox.draftTextToAgent };
}

test('regression handoff reveals the selected Agent and inserts only an unsent draft', () => {
  const { put, calls } = setup();
  const text = 'A 第 2 轮 → B 第 7 轮\n工作树 diff\n暂存区 diff\n现象';
  assert.equal(put({ run: 'r1' }, text), true);
  assert.deepEqual(calls, [['focus', 't1'], ['draft', 't1', text]]);
});

test('a vanished Agent or a composer failure is an explicit error', () => {
  assert.throws(() => setup({ alive: false }).put({ run: 'r1' }, 'text'), /可用的 Agent/);
  assert.throws(() => setup().put({ run: 'missing' }, 'text'), /不在当前工作区/);
  assert.throws(() => setup({ draftOK: false }).put({ run: 'r1' }, 'text'), /无法打开 Agent 输入框/);
});
