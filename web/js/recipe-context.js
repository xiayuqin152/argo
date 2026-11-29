// Runtime context collection for agent recipes (feat/agent-recipes). This is
// the only recipe module that touches the page; recipe-model.js stays pure.
// Every collector fails soft to "" so one absent surface (no editor, the
// optional internal integration off, no selection) becomes a missing
// variable, not a broken launch.
import { app } from './state.js';
import { focusedPane } from './terminals.js';
import { pickBranch, pickSelection, buildRecipeValues } from './recipe-model.js';

// The selected text of the focused terminal, if any.
function terminalSelection() {
  const p = focusedPane();
  const t = p?.term;
  return t && typeof t.hasSelection === 'function' && t.hasSelection() ? String(t.getSelection() || '') : '';
}

// The visible editor's current file and selection text. The editor bridge
// reports both through code-context's editor map; a passive file open is
// enough for {file}, {selection} needs a non-empty selection.
async function editorContext() {
  try {
    const { currentEditorRef } = await import('./code-context.js');
    const ref = currentEditorRef();
    return { file: ref?.ref?.path || '', selection: ref?.ref?.text || '' };
  } catch {
    return { file: '', selection: '' };
  }
}

// The root's MR link provider. The core bundle must not name the optional
// internal integration (the core-word guard test lets only main.js import
// that directory), so main.js registers the real badge reader here while
// the integration is available. The default returns "" so {mr} is reported
// as a missing variable rather than fabricated.
let mrProvider = null;
export function setMrProvider(fn) { mrProvider = typeof fn === 'function' ? fn : null; }
async function mrLink(cwd) {
  if (!mrProvider) return '';
  try {
    return (await mrProvider(cwd)) || '';
  } catch {
    return '';
  }
}

// collectRecipeSnapshot gathers every variable the page can know for an
// agent launch at cwd. Callers pass it through buildRecipeValues +
// renderRecipe; absent fields surface as missing variables.
export async function collectRecipeSnapshot(cwd = '') {
  const ws = app.ws;
  const [editor] = await Promise.all([editorContext()]);
  const snapshot = {
    workspace: ws?.name || '',
    branch: ws ? pickBranch(ws.roots || [], app.git, cwd) : '',
    file: editor.file,
    selection: pickSelection({ editorText: editor.selection, terminalText: terminalSelection() }),
    mr: await mrLink(cwd),
  };
  return snapshot;
}

// Values ready for renderRecipe, dropping empty fields.
export async function recipeValues(cwd = '') {
  return buildRecipeValues(await collectRecipeSnapshot(cwd));
}
