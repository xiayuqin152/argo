// Load the real workspace-notes.js with only its browser/network dependencies
// replaced. The race and conflict tests drive its actual asynchronous entries.
const STUBS = {
  './util.js': `
    export function h(sel, attrs, ...kids) {
      const m = sel.match(/^([a-z0-9-]+)?((?:[.#][\\w-]+)*)$/i);
      const el = document.createElement(m?.[1] || 'div');
      for (const part of (m?.[2] || '').match(/[.#][\\w-]+/g) || []) {
        if (part[0] === '.') el.classList.add(part.slice(1)); else el.id = part.slice(1);
      }
      if (attrs && (typeof attrs !== 'object' || attrs instanceof Node || Array.isArray(attrs))) { kids.unshift(attrs); attrs = null; }
      for (const [k, v] of Object.entries(attrs || {})) {
        if (v === undefined || v === null || v === false) continue;
        if (k.startsWith('on') && typeof v === 'function') el._on[k.slice(2).toLowerCase()] = v;
        else if (k === 'dataset') Object.assign(el.dataset, v);
        else el.setAttribute(k, v === true ? '' : v);
      }
      const add = (items) => { for (const k of items) {
        if (k === null || k === undefined || k === false) continue;
        if (Array.isArray(k)) add(k); else el.append(k instanceof Node ? k : document.createTextNode(String(k)));
      } };
      add(kids); return el;
    }
    export const icon = (name) => h('span.icon', { dataset: { icon: name } });
    export const bus = globalThis.__wnBus;
  `,
  './api.js': `export const apiFor = (host) => globalThis.__wnApis[host];`,
  './host-client.js': `export const activeHostID = () => 'local';`,
  './state.js': `export const app = globalThis.__wnApp;`,
  './ui.js': `export const toastError = (...args) => (globalThis.__wnToasts ||= []).push(args);`,
  './workspace-status.js': `export async function setWorkspaceStatus(ws, status) { ws.status = status; return true; }`,
  './workspace-lineage.js': `export const workspaceLineageDetails = () => document.createElement('section');`,
  './file-markdown.js': `export const renderFileMarkdown = (text) => [document.createTextNode(text)];`,
  './bridge.js': `export const openExternal = () => {};`,
};

export async function resolve(specifier, context, nextResolve) {
  if (context.parentURL?.endsWith('/workspace-notes.js') && STUBS[specifier]) {
    return { url: 'data:text/javascript,' + encodeURIComponent(STUBS[specifier]), shortCircuit: true };
  }
  return nextResolve(specifier, context);
}
