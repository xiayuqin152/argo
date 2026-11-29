// Page-owned Dark Reader settings. One broadcast updates every host browser;
// BrowserTabsController applies it live and caches it for the next first load.
import { app, saveSettings } from './state.js';
import { inNativeShell, post, shellHas, SHELL_CAP } from './bridge.js';
import { activeHostID } from './host-client.js';
import { browserDarkMode, browserDarkSite, validBrowserDarkExceptions } from './browser-dark-model.js';
import { bus, store } from './util.js';
import { effectiveAppearance } from './appearance.js';

// `appearance` is Argo's look on screen ('dark' | 'light'): the shell darkens
// pages in mode 'app' only while it is dark.
export function browserDarkMessage(settings, hostID = activeHostID(), persist = true, appearance = effectiveAppearance()) {
  return { type: 'browserDark', hostID, mode: settings.browserDarkMode, appearance, exceptions: settings.browserDarkExceptions, persist };
}

let lastPublished = '';
export function publishBrowserDark(persist = !store.unreadable('loom.settings')) {
  if (!inNativeShell() || !shellHas(SHELL_CAP.browserDarkAppearance) || !validBrowserDarkExceptions(app.settings.browserDarkExceptions)) return false;
  const message = browserDarkMessage(app.settings, activeHostID(), persist);
  const signature = JSON.stringify(message);
  if (signature === lastPublished) return true;
  if (!post(message)) return false;
  lastPublished = signature;
  return true;
}

// 「跟随系统」 flips (or a setting changes the look): pages follow at once.
bus.on('appearance', () => publishBrowserDark());

export function toggleBrowserDarkException(url) {
  const site = browserDarkSite(url);
  if (!site || browserDarkMode(app.settings.browserDarkMode) === 'site' || !validBrowserDarkExceptions(app.settings.browserDarkExceptions)) return false;
  const current = new Set(app.settings.browserDarkExceptions);
  if (current.has(site)) current.delete(site); else current.add(site);
  const next = [...current].sort();
  if (!validBrowserDarkExceptions(next)) return false;
  app.settings.browserDarkExceptions = next;
  saveSettings();
  return true;
}
