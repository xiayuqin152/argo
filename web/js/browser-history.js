// Settings › 浏览器 「浏览历史」: the address bar's completion source lives only
// in this Mac's preferences, one record per host (BrowserHistorySettings). One
// window shows every host, so each host has its own row and its own request;
// the shell confirms with that host's name and answers to that host (D50 Q3).
import { post } from './bridge.js';

// One row per host in the host order. With several hosts each row names its host.
export function historyRowModels(views) {
  const multi = views.length > 1;
  return views.map((v) => ({
    hostID: v.id,
    label: multi ? `浏览历史 · ${v.name}` : '浏览历史',
    button: multi ? `清除「${v.name}」在本地的浏览历史` : '清除这台远程在本地的浏览历史',
  }));
}

// Asks the shell to clear one host's history; it confirms natively first.
export const clearBrowserHistory = (hostID) => post({ type: 'browser', op: 'browserHistory', hostID, action: 'clear' });
