// Writes pre-A2 workspace UI records (`loom.ws.<id>`) with the page code of
// that time, for the UI_STEPS tests (layout-model.js):
//   v0: before 760a0346 (one codeHidden for every context, no editorState);
//   v1: 760a0346 … edb412c3^ (editorState 1, per-context `editor: {open, root}`).
//
//   git archive 760a0346^ web/js | tar -x -C /tmp/v0
//   git archive 760a0346 web/js | tar -x -C /tmp/v1
//   node web/dev/gen-legacy-ui-fixtures.mjs /tmp/v0/web/js /tmp/v1/web/js mac/Tests/LoomKitTests/Fixtures/a2-state/ui-legacy.json
import { writeFile } from 'node:fs/promises';
import { pathToFileURL } from 'node:url';
import path from 'node:path';

const [v0, v1, out] = process.argv.slice(2);
if (!v0 || !v1 || !out) { console.error('usage: gen-legacy-ui-fixtures.mjs <v0 web/js> <v1 web/js> <out.json>'); process.exit(2); }

const data = new Map();
const localStorage = {
  get length() { return data.size; }, key: (i) => [...data.keys()][i] ?? null,
  getItem: (k) => (data.has(k) ? data.get(k) : null), setItem: (k, v) => { data.set(k, String(v)); }, removeItem: (k) => { data.delete(k); },
};
globalThis.localStorage = localStorage;
Object.defineProperty(globalThis, 'navigator', { value: { platform: 'MacIntel', userAgent: 'Mac' }, configurable: true });
globalThis.document = { addEventListener() {}, hidden: false, documentElement: { classList: { add() {} }, dataset: {} } };
globalThis.window = { localStorage, addEventListener() {} };
const mod = (dir, name) => import(pathToFileURL(path.join(path.resolve(dir), name)).href);

const records = {};
{
  const s = await mod(v0, 'state.js');
  // The user closed the editor (one switch for every context).
  s.app.wsId = 'ws-v0-closed';
  s.app.ui = { ...s.defaultUi(), ctx: 'root:/home/u/alpha', codeHidden: true,
    contexts: { 'root:/home/u/alpha': { tabs: [{ id: 'tab-1', tree: { k: 't1' }, focus: 't1' }], active: 'tab-1', lastRoot: '/home/u/alpha' } } };
  s.saveUiNow();
  s.app.wsId = 'ws-v0-open';
  s.app.ui = { ...s.defaultUi(), ctx: 'root:/home/u/alpha', contexts: {} };
  s.saveUiNow();
}
{
  const s = await mod(v1, 'state.js');
  const ws = { id: 'ws-v1', roots: [{ path: '/home/u/alpha', git: true, kind: 'main' }, { path: '/home/u/beta', git: true, kind: 'main' }] };
  s.app.wsId = 'ws-v1-open';
  s.app.ui = { ...s.defaultUi(), ctx: 'root:/home/u/beta', contexts: {} };
  Object.assign(s.editorUi('root:/home/u/beta'), { open: true, root: '/home/u/beta' });
  s.ensureEditorState(ws, 'root:/home/u/beta');
  s.saveUiNow();
  s.app.wsId = 'ws-v1-closed';
  s.app.ui = { ...s.defaultUi(), ctx: 'root:/home/u/alpha', contexts: {} };
  Object.assign(s.editorUi('root:/home/u/alpha'), { open: false, root: '/home/u/alpha' });
  s.saveUiNow();
}
for (const [k, v] of data) if (k.startsWith('loom.ws.')) records[k] = v;
await writeFile(out, JSON.stringify({ source: { v0: '760a0346^ web/js', v1: '760a0346 web/js' }, records }, null, 2) + '\n');
console.log(`wrote ${out}: ${Object.keys(records).length} records`);
