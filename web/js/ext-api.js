// Extension host API for dynamically loaded Argo frontend extensions.
// Extensions listed in #loom-boot ("extensions") are imported at boot via
// loadExtensions(host) and register their UI hooks here without coupling core
// web/js modules to any specific extension.
import { boot } from './caps.js';
import { addContextProvider } from './palette.js';

let mrSource = null;
let noteMR = null;

export const overviewMrSource = {
  available: () => !!(mrSource && mrSource.available && mrSource.available()),
  info: (root) => (mrSource && mrSource.info ? mrSource.info(root) : null),
};

export const workspaceNoteMR = {
  facts: (url) => (noteMR && noteMR.facts ? noteMR.facts(url) : null),
  open: (url) => (noteMR && noteMR.open ? noteMR.open(url) : false),
};

export function registerContextProvider(provider) {
  if (typeof provider === 'function') addContextProvider(provider);
}

export function registerOverviewMRSource(source) {
  if (source && typeof source === 'object') mrSource = source;
}

export function registerWorkspaceNoteMR(handlers) {
  if (handlers && typeof handlers === 'object') noteMR = handlers;
}

export async function loadExtensions(host) {
  const list = Array.isArray(boot.extensions) ? boot.extensions : [];
  for (const ext of list) {
    if (!ext || typeof ext.entry !== 'string' || !ext.entry) continue;
    try {
      const mod = await import(ext.entry);
      if (mod && typeof mod.activate === 'function') {
        await mod.activate(host);
      }
    } catch (err) {
      console.warn(`argo ext ${ext.id || ext.entry} failed to load:`, err);
    }
  }
}
