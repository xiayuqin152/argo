// Feature switches from the capability list loomd reports (docs/api.md v1.10:
// the page turns features on by capability name, never by comparing
// versions). loomd embeds this page, so only names that really vary with the
// host or configuration are switches here; the names this page uses are
// listed in web/docs/misc.md.
//
// loomd writes the list into index.html when it serves the page, together with
// the host name (`#loom-boot`, docs/api.md 「首屏数据内联」).
// The first paint uses it; GET /api/health still runs and only emits `caps`
// when its list differs.
import { bus } from './util.js';

export const CAP = {
  chatChanges: 'chat.changes',    // wake the chat reader when the CLI writes new records
  terminalDialog: 'terminal.dialog', // read and answer screen-verified Claude Yes/No menus in ChatUI
  terminalSuggestion: 'terminal.suggestion', // read post-turn prompt suggestions and retain focus for reverse-video dim hints
  taskHistory: 'tasks.scoped-history', // include earlier runs of this conversation in a paged task list
  source: 'files.source',        // symbol navigation, including references and outlines
  desktopRouter: 'desktop.router', // this daemon is the Mac app's local serve: GET /api/hosts and /api/hosts/{id}/…
  argoUpdate: 'runtime.argo-update', // Linux argo serve supervised self-update: GET/POST /api/runtime/argo[/update]
};

function readBoot() {
  const el = globalThis.document?.getElementById?.('loom-boot');
  if (!el) return {};
  try {
    const v = JSON.parse(el.textContent);
    return v && typeof v === 'object' ? v : {};
  } catch {
    return {};
  }
}
// {version, commit, build, capabilities, host, installations, warnings}: the GET /api/health fields of
// the same names at the moment loomd served the page.
export const boot = readBoot();

const toSet = (list) => new Set(Array.isArray(list) ? list.filter((x) => typeof x === 'string') : []);
let caps = toSet(boot.capabilities);
export function setCaps(list) {
  const next = toSet(list);
  if (next.size === caps.size && [...next].every((c) => caps.has(c))) return;
  caps = next;
  bus.emit('caps', caps);
}
export const hasCap = (name) => caps.has(name);

// The one 「能力就绪」 point: the list is known (from the page) and boot has
// drawn its first screen. `caps` fires only when the list changes, so a
// module that starts something once capabilities are known, outside the
// cold-start burst, waits here instead. Each fn runs once; a late caller
// runs on the next microtask.
let ready = false;
const readyFns = [];
export function onCapsReady(fn) {
  if (ready) queueMicrotask(fn);
  else readyFns.push(fn);
}
export function capsReady() {
  ready = true;
  for (const fn of readyFns.splice(0)) fn();
}
