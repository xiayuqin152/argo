// Load the real shortcut capture/dispatcher modules with their unrelated page
// dependencies replaced by the event fixture in custom-shortcuts.test.mjs.
const FIXTURE = 'globalThis.__shortcutCaptureFixture';
const source = (text) => ({ url: 'data:text/javascript,' + encodeURIComponent(text), shortCircuit: true });

export async function resolve(specifier, context, nextResolve) {
  const owner = context.parentURL || '';
  if (!owner.endsWith('/web/js/commands.js') && !owner.endsWith('/web/js/custom-shortcuts.js')) return nextResolve(specifier, context);
  if (specifier === './util.js') return source(`
    export const isMac = true;
    export const h = (...args) => ${FIXTURE}.h(...args);
    export const bus = ${FIXTURE}.bus;
    export const asset = (p) => p;
    export const ensureStylesheet = () => null;
  `);
  if (specifier === './state.js') return source(`
    export const app = ${FIXTURE}.app;
    export const saveSettings = () => ${FIXTURE}.saveSettings();
  `);
  if (specifier === './settings.js') return source(`
    export const settingsCategories = ${FIXTURE}.categories;
    export const settingsOpen = () => true;
  `);
  if (specifier === './bridge.js') return source(`
    export const inNativeShell = () => false;
    export const shellHas = () => false;
    export const post = () => {};
    export const SHELL_CAP = { shortcutOverrides: 'shortcut.overrides' };
  `);
  if (specifier === './ui.js') return source(`
    const stack = [];
    const extOpen = () => !!${FIXTURE}.dialogOpen?.();
    export const dialogOpen = () => extOpen() || stack.length > 0;
    export const menuOpen = () => !!${FIXTURE}.menuOpen?.();
    export function registerDialog(dialog) {
      stack.push(dialog);
      return {
        isTop: () => !extOpen() && stack[stack.length - 1] === dialog,
        remove: () => { const i = stack.indexOf(dialog); if (i >= 0) stack.splice(i, 1); },
      };
    }
    export function consumeDialogShortcut(id, event) {
      if (menuOpen() || extOpen()) return true;
      const top = stack[stack.length - 1];
      if (!top) return false;
      top.onShortcut?.(id, event);
      return true;
    }
    export const toast = (...args) => ${FIXTURE}.toasts.push(args);
  `);
  return nextResolve(specifier, context);
}
