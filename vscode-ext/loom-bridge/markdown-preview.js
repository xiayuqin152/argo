/* Mermaid 11.12.1 (MIT) is loaded from the extension, without a CDN. */
(() => {
  'use strict';
  let nextID = 0;
  // VS Code loads preview contributions with async script tags: array order
  // is not execution order. Chain the local bundle explicitly with its nonce.
  const ownScript = document.currentScript;
  const loaded = new Promise((resolve, reject) => {
    const script = document.createElement('script');
    script.src = new URL('mermaid.min.js', ownScript.src).href;
    script.nonce = ownScript.nonce;
    script.onload = () => resolve(globalThis.mermaid);
    script.onerror = () => reject(new Error('Mermaid 发行包加载失败'));
    document.head.append(script);
  }).then((mermaid) => {
    mermaid.initialize({
      startOnLoad: false, securityLevel: 'strict', suppressErrorRendering: true,
      theme: document.body.classList.contains('vscode-dark') ? 'dark' : 'default',
      secure: ['secure', 'securityLevel', 'startOnLoad', 'suppressErrorRendering', 'maxTextSize', 'maxEdges'],
    });
    return mermaid;
  });
  let queue = Promise.resolve();
  function update() {
    // VS Code replaces preview content on edits; keep renders sequential and
    // leave detached nodes alone when an earlier render completes late.
    queue = queue.catch(() => {}).then(async () => {
      const mermaid = await loaded;
      for (const node of document.querySelectorAll('pre.loom-mermaid:not([data-rendered])')) {
        const source = node.textContent;
        node.dataset.rendered = 'true';
        try {
          const { svg } = await mermaid.render(`loom-mermaid-${++nextID}`, source);
          if (!node.isConnected) continue;
          node.innerHTML = svg;
          node.classList.add('loom-mermaid-ready');
          node.setAttribute('aria-label', 'Mermaid 图');
        } catch (error) {
          const message = `Mermaid 渲染失败：${error.message || error}`;
          if (!node.isConnected) continue;
          const alert = document.createElement('div');
          alert.className = 'loom-mermaid-error'; alert.setAttribute('role', 'alert');
          alert.textContent = message;
          node.prepend(alert); // keep the original source available
        }
      }
      globalThis.loomMarkdownErrors = [...document.querySelectorAll('.loom-mermaid-error')].map((e) => e.textContent);
      await document.fonts.ready;
      await Promise.all([...document.images].map((img) => img.complete ? undefined : new Promise((resolve) => {
        img.addEventListener('load', resolve, { once: true });
        img.addEventListener('error', resolve, { once: true });
      })));
    }).catch((error) => {
      const message = `Mermaid 渲染失败：${error.message || error}`;
      globalThis.loomMarkdownErrors = [message];
      const alert = document.createElement('div'); alert.className = 'loom-mermaid-error';
      alert.setAttribute('role', 'alert'); alert.textContent = message; document.body.prepend(alert);
    });
    globalThis.loomMarkdownReady = queue;
  }
  window.addEventListener('vscode.markdown.updateContent', update);
  update();
})();
