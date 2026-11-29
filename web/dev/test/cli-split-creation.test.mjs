import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';

const read = name => fs.readFileSync(new URL(`../../js/${name}`, import.meta.url), 'utf8');
const section = (source, start, end) => {
  const from = source.indexOf(start), to = source.indexOf(end, from);
  assert.ok(from >= 0 && to > from, start);
  return source.slice(from, to);
};

// Execute the shipped main.js hook and terminals.js consumer. Stop at the
// private transport boundary, so this semantic check cannot create a real PTY.
for (const direction of ['right', 'down']) test(`CLI ${direction} split requests a new shell beside the existing source`, async () => {
  const requests = [];
  const key = 'terminal:source', ctx = 'root:/repo';
  const pane = { id: 'source', key, kind: 'terminal', ctx, info: { cwd: '/repo' }, term: { cols: 90, rows: 25 } };
  const tab = {};
  const focus = { hostID: 'private', wsID: 'workspace' };
  const sandbox = vm.createContext({
    focusRef: () => focus, stillFocused: () => true,
    apiFor: () => ({ createTerminalIO: async body => {
      requests.push(body);
      throw new Error('private fixture transport: no PTY created');
    } }),
    panes: new Map([[key, pane]]), tabOf: () => tab,
    cur: () => ctx, exitPaneZoom() {}, defaultRoot: () => '/repo',
    pendingSplits: new Map(), renderTab() {}, toastError() {}, h: () => ({}),
    term: { paneOf: id => id === pane.id ? pane : null, focusTerminal: id => id === pane.id },
  });
  vm.runInContext(section(read('terminals.js'), 'async function split(key,', '// FT110-01 均分窗格'), sandbox);
  sandbox.term.splitPane = sandbox.split;
  vm.runInContext(`var hooks = ({${section(read('main.js'), '  splitTerminal: (id, direction)', '  terminalTitle:')}});`, sandbox);
  assert.equal(await sandbox.hooks.splitTerminal('source', direction), false);
  assert.deepEqual(JSON.parse(JSON.stringify(requests)), [{
    ws: 'workspace', cwd: '/repo', context: ctx, sourceTerminal: 'source', cols: 90, rows: 25,
  }]);
});
