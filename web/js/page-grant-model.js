// The user hands one browser page to one Agent by quoting the page (or its
// selection) or picking an element and putting it into that Agent's composer.
// loomd needs an explicit grant for exactly that run (docs/browser.md
// 「Session 与顶层浏览器 tab」): only the receiving Agent may then drive the
// page, other Agents stay refused, and the grant never allows closing it.

// pageGrantFor returns the grant request a delivery to pane needs, or null
// when the pane has no Agent run (a hand-started shell), or there is no page.
export function pageGrantFor(pane, tab, ws = pane?.ws) {
  const run = pane?.agent?.run;
  if (!run || !tab || !ws) return null;
  return { ws, tab, run };
}

// grantPage sends the grant through apiGrant (api.grantBrowserPage). → the
// request's promise, or null when no grant is needed.
export function grantPage(apiGrant, pane, tab, ws) {
  const g = pageGrantFor(pane, tab, ws);
  return g ? apiGrant(g.ws, g.tab, g.run) : null;
}
