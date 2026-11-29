// Page error collection with source attribution.
//
// The Loom page embeds openvscode-server under /vscode/. Its workbench logs
// internal errors ("Canceled: Canceled", "[lifecycle] … join …") that say
// nothing about Loom. Ignore only messages that belong to that iframe: the
// CDP execution context is mapped to its frame id (Runtime events) and the
// frame id to its URL (Page events / getFrameTree). Never match the message
// text, and never drop a message whose context cannot be attributed.
export function trackPageErrors(page, { console: collectConsole = true } = {}) {
  const errors = [];
  const frameURL = new Map(); // frameId -> url
  const ctxFrame = new Map(); // executionContextId -> frameId

  const recordTree = (node) => {
    if (!node?.frame) return;
    frameURL.set(node.frame.id, node.frame.url || '');
    for (const child of node.childFrames || []) recordTree(child);
  };
  const isVSCodeURL = (url) => /\/vscode\//.test(String(url || ''));
  const isVSCode = (executionContextId, url) =>
    isVSCodeURL(url) || isVSCodeURL(frameURL.get(ctxFrame.get(executionContextId)));

  page.on('Page.frameNavigated', ({ frame }) => {
    if (frame) frameURL.set(frame.id, frame.url || '');
  });
  page.on('Page.frameDetached', ({ frameId }) => { frameURL.delete(frameId); });
  page.on('Runtime.executionContextCreated', ({ context }) => {
    if (context?.auxData?.frameId) ctxFrame.set(context.id, context.auxData.frameId);
  });
  page.on('Runtime.executionContextDestroyed', ({ executionContextId }) => { ctxFrame.delete(executionContextId); });
  page.on('Runtime.executionContextsCleared', () => { ctxFrame.clear(); });

  page.on('Runtime.exceptionThrown', (p) => {
    if (isVSCode(p.executionContextId, p.exceptionDetails?.url)) return;
    errors.push('exception: ' + (p.exceptionDetails?.exception?.description || p.exceptionDetails?.text));
  });
  page.on('Runtime.consoleAPICalled', (p) => {
    if (!collectConsole) return;
    if (p.type !== 'error' && p.type !== 'assert') return;
    if (isVSCode(p.executionContextId)) return;
    errors.push('console.' + p.type + ': ' + p.args.map((a) => a.value ?? a.description).join(' '));
  });
  return {
    errors,
    clear() { errors.length = 0; },
    // Call after registering: Runtime.enable replays existing execution
    // contexts and getFrameTree fills the URLs of already-loaded frames.
    async enable() {
      await page.send('Runtime.enable');
      await page.send('Page.enable');
      recordTree((await page.send('Page.getFrameTree'))?.frameTree);
    },
  };
}
