// Pure recipe-template helpers (feat/agent-recipes), the JS mirror of
// internal/quickcommands/recipe.go. No DOM access, so these run under
// node --test; the two sides share the same token grammar, whitelist and
// missing-variable semantics. A variable with no value is an explicit
// failure — the launch is refused with the names, never filled with "".

export const RECIPE_VARS = {
  branch: '当前仓库分支',
  selection: '终端或编辑器选中的文本',
  file: '编辑器当前文件',
  mr: '当前仓库的 MR 链接',
  workspace: '工作区名称',
};

const TOKEN = /\{([a-z]+)\}/g;

// The distinct variable names the template references, in first-use order.
// An unknown name is an error (reported as {unknown}) so a typo cannot
// survive until launch.
export function extractVars(template) {
  const vars = [];
  let m;
  TOKEN.lastIndex = 0;
  while ((m = TOKEN.exec(String(template || '')))) {
    const name = m[1];
    if (!Object.hasOwn(RECIPE_VARS, name)) return { vars: [], unknown: name };
    if (!vars.includes(name)) vars.push(name);
  }
  return { vars, unknown: '' };
}

// Fills every {var}. Returns the rendered text only when every referenced
// variable has a non-empty value; otherwise missing lists the sorted names
// and text is "" (the caller must not launch a half-rendered prompt).
export function renderRecipe(template, values = {}) {
  const { vars, unknown } = extractVars(template);
  if (unknown) return { text: '', missing: [], unknown };
  const missing = vars.filter((name) => !String(values[name] ?? '').trim());
  if (missing.length) return { text: '', missing: [...missing].sort(), unknown: '' };
  return {
    text: String(template).replace(TOKEN, (token, name) => values[name]),
    missing: [],
    unknown: '',
  };
}

// The human line naming what is missing, for the refusal toast/dialog.
export function missingRecipeText(names) {
  return '配方缺少变量：' + names.map((n) => `{${n}}`).join('、');
}

// The one-line description each editor chip shows.
export const recipeVarLabel = (name) => RECIPE_VARS[name] || name;

// buildRecipeValues maps a collected context snapshot to the whitelisted
// variable values. Every field is optional; an absent one stays out of the
// map and renderRecipe then reports it missing.
// snapshot:
//   {branch, selection, file, mr, workspace}
export function buildRecipeValues(snapshot = {}) {
  const values = {};
  for (const name of Object.keys(RECIPE_VARS)) {
    const v = snapshot[name];
    if (typeof v === 'string' && v.trim()) values[name] = v;
  }
  return values;
}

// pickBranch resolves the branch for cwd from the workspace view's roots
// (the view carries git.branch without an extra request), falling back to a
// root->status map (GET /api/git/status). "" means no branch is known.
export function pickBranch(roots = [], gitMap = new Map(), cwd = '') {
  const direct = roots.find((r) => r.path === cwd);
  const containing = cwd ? roots.find((r) => cwd === r.path || cwd.startsWith(r.path.replace(/\/+$/, '') + '/')) : null;
  const root = direct || containing || roots[0];
  if (!root) return '';
  return root.git?.branch || gitMap.get(root.path)?.branch || '';
}

// pickSelection chooses what {selection} expands to: the editor's selection
// wins (it carries the selected source text), else the focused terminal's
// selected output. Empty when the user selected nothing.
export function pickSelection({ editorText = '', terminalText = '' } = {}) {
  const editor = String(editorText || '').trim();
  if (editor) return editorText;
  return String(terminalText || '').trim() ? terminalText : '';
}
