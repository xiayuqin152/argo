// The user's page grant for a quote or an element pick (page-grant-model.js).
// Fire-and-forget: the chip is already in the composer, so a failed grant must
// not lose it. The Agent's later command explains the refusal and tells it to
// open the page in its own browser tab.
import { api } from './api.js';
import { toastError } from './ui.js';
import { grantPage } from './page-grant-model.js';

export function grantPageTo(pane, tab, ws = pane?.ws) {
  const sent = grantPage(api.grantBrowserPage, pane, tab, ws);
  sent?.catch((e) => toastError('把页面交给 Agent 失败：', e, { kind: 'warn' }));
  return sent;
}
