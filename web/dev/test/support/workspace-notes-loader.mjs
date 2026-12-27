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
        if (k === 'key') el._key = String(v);
        else if (k.startsWith('on') && typeof v === 'function') el._on[k.slice(2).toLowerCase()] = v;
        else if (k === 'dataset') Object.assign(el.dataset, v);
        else el.setAttribute(k, v === true ? '' : v);
      }
      const add = (items) => { for (const k of items) {
        if (k === null || k === undefined || k === false) continue;
        if (Array.isArray(k)) add(k); else el.append(k instanceof Node ? k : document.createTextNode(String(k)));
      } };
      add(kids); return el;
    }
    const kindOf = (node) => node.nodeType === 1 ? node.tagName : '#text';
    function removeNode(o) {
      if (typeof o.remove === 'function') o.remove();
      else if (o.parentNode) {
        o.parentNode.childNodes = o.parentNode.childNodes.filter((n) => n !== o);
        o.parentNode = null;
      }
    }
    function patchNode(o, n) {
      if (o.nodeType !== 1) {
        if (o.textContent !== n.textContent) o.textContent = n.textContent;
        return;
      }
      o._key = n._key;
      for (const k of Object.keys(o._on)) if (!(k in n._on)) delete o._on[k];
      Object.assign(o._on, n._on);
      if (o.className !== n.className) o.className = n.className;
      for (const k of Object.keys(o.dataset)) if (!(k in n.dataset)) delete o.dataset[k];
      Object.assign(o.dataset, n.dataset);
      for (const [k, v] of Object.entries(n.attrs)) if (o.attrs[k] !== v) o.setAttribute(k, v);
      for (const k of Object.keys(o.attrs)) if (!(k in n.attrs)) o.removeAttribute(k);
      morph(o, [...n.childNodes]);
    }
    export function morph(parent, next) {
      const fresh = (Array.isArray(next) ? next : [next]).filter((n) => n !== null && n !== undefined && n !== false);
      const olds = [...parent.childNodes];
      const current = new Set(olds);
      const match = new Array(fresh.length);
      const taken = new Set();
      for (let i = 0; i < fresh.length; i++) {
        if (current.has(fresh[i])) { match[i] = fresh[i]; taken.add(fresh[i]); }
      }
      const byKey = new Map();
      const loose = new Map();
      for (const o of olds) {
        if (taken.has(o)) continue;
        if (o._key !== undefined && !byKey.has(o._key)) byKey.set(o._key, o);
        else {
          const k = kindOf(o);
          let q = loose.get(k);
          if (!q) loose.set(k, q = { list: [], head: 0 });
          q.list.push(o);
        }
      }
      for (let i = 0; i < fresh.length; i++) {
        if (match[i]) continue;
        const n = fresh[i];
        let o;
        if (n._key !== undefined) {
          const cand = byKey.get(n._key);
          if (cand && kindOf(cand) === kindOf(n)) o = cand;
        } else {
          const q = loose.get(kindOf(n));
          if (q && q.head < q.list.length) o = q.list[q.head++];
        }
        if (!o) continue;
        match[i] = o;
        taken.add(o);
        patchNode(o, n);
      }
      const want = fresh.map((n, i) => match[i] || n);
      const keep = new Set(want);
      for (const o of olds) if (!keep.has(o)) removeNode(o);
      const remaining = [...parent.childNodes];
      let oi = 0, ordered = true;
      for (const n of want) {
        if (n.parentNode !== parent) continue;
        while (oi < remaining.length && remaining[oi] !== n) oi++;
        if (oi >= remaining.length) { ordered = false; break; }
        oi++;
      }
      let ref = null;
      for (let i = want.length - 1; i >= 0; i--) {
        const n = want[i];
        if (n.parentNode !== parent || !ordered) parent.insertBefore(n, ref);
        ref = n;
      }
    }
    export const icon = (name) => h('span.icon', { dataset: { icon: name } });
    export const bus = globalThis.__wnBus;
  `,
  './api.js': `export const apiFor = (host) => globalThis.__wnApis[host];`,
  './host-client.js': `export const activeHostID = () => 'local';`,
  './state.js': `export const app = globalThis.__wnApp;`,
  './ui.js': `
    const stack = [];
    export const toastError = (...args) => (globalThis.__wnToasts ||= []).push(args);
    export const menuOpen = () => !!globalThis.__wnMenuOpen;
    export const registerDialog = (d) => {
      stack.push(d);
      return {
        isTop: () => stack[stack.length - 1] === d,
        remove: () => { const i = stack.indexOf(d); if (i >= 0) stack.splice(i, 1); },
      };
    };
  `,
  './workspace-status.js': `export async function setWorkspaceStatus(ws, status) { ws.status = status; return true; }`,
  './workspace-lineage.js': `export const workspaceLineageDetails = () => document.createElement('section');`,
  './file-markdown.js': `export const renderFileMarkdown = (text, opts) => {
    globalThis.__wnMarkdownCalls = (globalThis.__wnMarkdownCalls || 0) + 1;
    if (typeof globalThis.__wnRenderMarkdown === 'function') return globalThis.__wnRenderMarkdown(text, opts);
    return [document.createTextNode(text)];
  };`,
  './bridge.js': `export const openExternal = () => {};`,
  './link-actions.js': `export const openSystem = (...args) => (globalThis.__wnOpenSystem ||= []).push(args);`,
};

export async function resolve(specifier, context, nextResolve) {
  if (context.parentURL?.endsWith('/workspace-notes.js') && STUBS[specifier]) {
    return { url: 'data:text/javascript,' + encodeURIComponent(STUBS[specifier]), shortCircuit: true };
  }
  return nextResolve(specifier, context);
}
