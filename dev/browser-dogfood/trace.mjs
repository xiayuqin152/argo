// Opt-in diagnostics only: task decisions never read this event stream.
import fs from 'node:fs';
import path from 'node:path';

const source = `(() => {
  if (globalThis.__dogfoodTraceInstalled) return;
  globalThis.__dogfoodTraceInstalled = true;
  let seq = 0; const ids = new WeakMap();
  const node = el => {
    if (!el || el.nodeType !== 1) return null;
    if (!ids.has(el)) ids.set(el, ++seq);
    return { node: ids.get(el), tag: el.localName, id: el.id, role: el.getAttribute('role'),
      name: el.getAttribute('aria-label'), text: [...el.childNodes].filter(n => n.nodeType === 3).map(n => n.textContent).join('').trim().slice(0, 80),
      expanded: el.getAttribute('aria-expanded'), connected: el.isConnected };
  };
  const emit = row => __loomDogfoodTrace(JSON.stringify({ at: performance.timeOrigin + performance.now(), url: location.href, ...row }));
  for (const type of ['pointerover','pointerenter','pointerout','pointerleave','pointermove','mouseover','mouseenter','mouseout','mouseleave','mousemove','mousedown','mouseup','click','focus','blur','focusin','focusout','keydown','keyup','scroll']) {
    document.addEventListener(type, e => emit({ kind: 'event', type, target: node(e.target), related: node(e.relatedTarget), path: e.composedPath().slice(0, 5).map(node).filter(Boolean),
      x: e.clientX, y: e.clientY, key: e.key, trusted: e.isTrusted, active: node(document.activeElement), scroll: [scrollX, scrollY] }), true);
  }
  new MutationObserver(rows => {
    for (const m of rows) emit({ kind: 'mutation', target: node(m.target), type: m.type, attribute: m.attributeName,
      previous: m.oldValue, value: m.attributeName ? m.target.getAttribute(m.attributeName) : undefined,
      added: [...m.addedNodes].map(node).filter(Boolean), removed: [...m.removedNodes].map(node).filter(Boolean) });
  }).observe(document, { subtree: true, childList: true, attributes: true, attributeOldValue: true,
    attributeFilter: ['aria-expanded','aria-hidden','aria-selected','aria-activedescendant','tabindex','class','style'] });
  emit({ kind: 'installed' });
})()`;

export function eventTrace(output, enabled) {
  let command;
  const log = row => { if (enabled) fs.appendFileSync(path.join(output, 'events.jsonl'), JSON.stringify({ at: Date.now(), command, ...row }) + '\n'); };
  return {
    mark(id, op, stage, detail = {}) { command = { id, op }; log({ kind: 'host', stage, ...detail }); },
    async attach(page) {
      if (!enabled) return;
      page.on('Runtime.bindingCalled', e => { if (e.name === '__loomDogfoodTrace') log(JSON.parse(e.payload)); });
      page.on('Runtime.exceptionThrown', e => log({ kind: 'exception', details: e.exceptionDetails }));
      await page.send('Runtime.addBinding', { name: '__loomDogfoodTrace', executionContextName: 'loom-dogfood-trace' });
      await page.send('Page.addScriptToEvaluateOnNewDocument', { source, worldName: 'loom-dogfood-trace' });
      const tree = await page.send('Page.getFrameTree');
      const world = await page.send('Page.createIsolatedWorld', { frameId: tree.frameTree.frame.id, worldName: 'loom-dogfood-trace' });
      const evaluated = await page.send('Runtime.evaluate', { expression: source, contextId: world.executionContextId });
      if (evaluated.exceptionDetails) throw new Error('Dogfood trace failed: ' + evaluated.exceptionDetails.text);
    },
  };
}
