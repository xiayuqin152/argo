// Node test loader: the page imports xterm from absolute /vendor/ URLs, which
// Node cannot resolve. The settings-page test only builds DOM, never opens a
// terminal, so every vendor module resolves to the same inert stub.
const STUB = `
export class Terminal { constructor() { this.buffer = { active: {} }; this.options = {}; }
  open() {} write() {} onData() {} onResize() {} dispose() {} focus() {} blur() {}
  loadAddon() {} reset() {} clear() {} scrollToBottom() {} getSelection() { return ''; } }
export class FitAddon { activate() {} fit() {} dispose() {} }
export class Unicode11Addon { activate() {} }
export class SearchAddon { findNext() {} findPrevious() {} }
export class WebglAddon { activate() {} }
`;
const URL = 'data:text/javascript,' + encodeURIComponent(STUB);

export async function resolve(specifier, context, nextResolve) {
  if (specifier.startsWith('/vendor/')) return { url: URL, shortCircuit: true };
  return nextResolve(specifier, context);
}
