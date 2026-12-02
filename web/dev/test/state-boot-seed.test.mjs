// WTC-04: loadUi() seeds layoutWriteState for up-to-date UI_VERSION records so
// unchanged boots perform zero localStorage.setItem writes and zero layoutSave
// native IPC posts, while real edits serialize once and still flush cleanly.
import test from 'node:test';
import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import { UI_VERSION } from '../../js/layout-model.js';

const BOOT = fileURLToPath(new URL('./support/state-boot.mjs', import.meta.url));
const HOST = 'host-seed-test';
const CAPS = ['layout.patch', 'agent.notify', 'page.state'];

function runBoot(input) {
  return JSON.parse(execFileSync(process.execPath, [BOOT], { input: JSON.stringify(input), encoding: 'utf8' }));
}

test('WTC-04: unchanged UI_VERSION record skips localStorage write and native layoutSave IPC on boot', () => {
  const savedUi = {
    ctx: 'root:/repo',
    contexts: { 'root:/repo': { tabs: [{ id: 'tab-1', tree: { k: 'terminal', id: 't1' }, focus: 'terminal:t1' }], active: 'tab-1', lastRoot: '/repo' } },
    sizes: { sidebar: 280, code: 0.46 },
    codeHidden: false,
    codeFocused: false,
    codeFocusRestore: null,
    editorTabs: { tabs: [{ id: 'e1', title: 'repo', context: 'root:/repo', roots: ['/repo'] }], active: 'e1', manual: true },
    floatingTerminal: null,
    editorState: UI_VERSION,
    sidebarHidden: false,
    selected: [],
    moreOpen: false,
    collapsed: [],
    follow: {},
  };
  const key = `loom.ws.${HOST}.w1`;
  const savedAtKey = `loom.layout.savedAt.${HOST}.w1`;
  const raw = JSON.stringify(savedUi);
  const out = runBoot({
    localStorage: {
      'loom.layout.owner': HOST,
      [`loom.lastWs.${HOST}`]: JSON.stringify('w1'),
      [key]: raw,
      [savedAtKey]: '1000',
    },
    shell: { hostID: HOST, caps: CAPS },
    actions: [
      { do: 'loadAndSave', ws: 'w1' },
    ],
  });
  assert.equal(out.results[0], true);
  assert.equal(out.localStorage[savedAtKey], '1000', 'unchanged load+save must not bump savedAt');
  assert.equal(out.posts.filter((p) => p.type === 'layoutSave').length, 0, 'unchanged boot must send zero layoutSave IPC');

  // A real layout change after loadUi still persists and posts layoutSave cleanly.
  const edited = { ...savedUi, codeHidden: true };
  const outEdited = runBoot({
    localStorage: {
      'loom.layout.owner': HOST,
      [`loom.lastWs.${HOST}`]: JSON.stringify('w1'),
      [key]: raw,
      [savedAtKey]: '1000',
    },
    shell: { hostID: HOST, caps: CAPS },
    actions: [
      { do: 'loadUi', ws: 'w1' },
      { do: 'saveUi', ws: 'w1', ui: edited },
    ],
  });
  assert.equal(outEdited.results[1], true);
  assert.equal(JSON.parse(outEdited.localStorage[key]).codeHidden, true);
  assert.equal(outEdited.posts.filter((p) => p.type === 'layoutSave').length, 1, 'real edit sends one layoutSave IPC');
});
