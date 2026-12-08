/* Mermaid 11.12.1 (MIT) is loaded from the extension, without a CDN. */
(() => {
  'use strict';
  let nextID = 0;
  // VS Code loads preview contributions with async script tags: array order
  // is not execution order. Capture the script URL/nonce synchronously and
  // load the 2.7 MB bundle lazily only when a Mermaid block actually exists.
  const ownScript = document.currentScript;
  const mermaidUrl = ownScript ? new URL('mermaid.min.js', ownScript.src).href : 'mermaid.min.js';
  const scriptNonce = ownScript ? ownScript.nonce : '';
  const MAX_CACHE = 256;
  const svgCache = new Map();
  let mermaidPromise = null;
  let initializedTheme = null;

  function currentTheme() {
    return document.body.classList.contains('vscode-dark') ? 'dark' : 'default';
  }
  function initMermaid(mermaid, theme) {
    if (initializedTheme === theme) return;
    mermaid.initialize({
      startOnLoad: false, securityLevel: 'strict', suppressErrorRendering: true,
      theme,
      secure: ['secure', 'securityLevel', 'startOnLoad', 'suppressErrorRendering', 'maxTextSize', 'maxEdges'],
    });
    initializedTheme = theme;
  }
  function getMermaid() {
    if (!mermaidPromise) {
      mermaidPromise = new Promise((resolve, reject) => {
        const script = document.createElement('script');
        script.src = mermaidUrl;
        if (scriptNonce) script.nonce = scriptNonce;
        script.onload = () => resolve(globalThis.mermaid);
        script.onerror = () => {
          mermaidPromise = null;
          reject(new Error('Mermaid 发行包加载失败'));
        };
        document.head.append(script);
      });
    }
    return mermaidPromise.then((mermaid) => {
      initMermaid(mermaid, currentTheme());
      return mermaid;
    });
  }
  function cacheGet(key) {
    if (!svgCache.has(key)) return undefined;
    const svg = svgCache.get(key);
    svgCache.delete(key);
    svgCache.set(key, svg);
    return svg;
  }
  function cacheSet(key, svg) {
    if (svgCache.has(key)) svgCache.delete(key);
    svgCache.set(key, svg);
    if (svgCache.size > MAX_CACHE) svgCache.delete(svgCache.keys().next().value);
  }
  function applySvg(node, svg) {
    node.innerHTML = svg;
    node.classList.add('loom-mermaid-ready');
    node.setAttribute('aria-label', 'Mermaid 图');
  }

  let queue = Promise.resolve();
  function update() {
    const theme = currentTheme();
    const pending = [...document.querySelectorAll('pre.loom-mermaid:not([data-rendered])')];
    const toRender = [];
    for (const node of pending) {
      const source = node.textContent;
      const key = `${theme}\0${source}`;
      const cached = cacheGet(key);
      if (cached !== undefined) {
        node.dataset.rendered = 'true';
        applySvg(node, cached);
      } else {
        toRender.push({ node, source });
      }
    }
    // VS Code replaces preview content on edits; keep renders sequential and
    // leave detached nodes alone when an earlier render completes late.
    queue = queue.catch(() => {}).then(async () => {
      if (toRender.length > 0) {
        const mermaid = await getMermaid();
        for (const item of toRender) {
          const { node, source } = item;
          if (!node.isConnected || node.dataset.rendered === 'true') continue;
          const liveTheme = currentTheme();
          const key = `${liveTheme}\0${source}`;
          const cached = cacheGet(key);
          node.dataset.rendered = 'true';
          if (cached !== undefined) {
            applySvg(node, cached);
            continue;
          }
          initMermaid(mermaid, liveTheme);
          try {
            const { svg } = await mermaid.render(`loom-mermaid-${++nextID}`, source);
            if (typeof svg === 'string' && svg) cacheSet(key, svg);
            if (!node.isConnected) continue;
            applySvg(node, svg);
          } catch (error) {
            const message = `Mermaid 渲染失败：${error.message || error}`;
            if (!node.isConnected) continue;
            const alert = document.createElement('div');
            alert.className = 'loom-mermaid-error'; alert.setAttribute('role', 'alert');
            alert.textContent = message;
            node.prepend(alert); // keep the original source available
          }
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
