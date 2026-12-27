// v1.48. Installed only in Argo's isolated content world. No page-world
// hooks, attributes, styles or globals. Values leave this world only after
// sensitive fields have been replaced with a variable.
(() => {
  if (globalThis.__loomDemo) return;
  const documents = new Map();
  let editSeq = 0;
  const sensitive = new WeakMap();
  const FORM_SEL = 'input,textarea,select,[autocomplete]';
  const category = el => {
    if (el.type === 'password') return 'password';
    const raw = el.getAttribute?.('autocomplete') || el.autocomplete;
    if (!raw) return '';
    const tokens = String(raw).toLowerCase().split(/\s+/);
    if (tokens.some(v => v === 'current-password' || v === 'new-password')) return 'password';
    if (tokens.includes('one-time-code')) return 'otp';
    const cc = tokens.find(v => v.startsWith('cc-'));
    return cc ? cc.replace(/-/g, '_') : '';
  };
  const secret = el => {
    if (!el) return '';
    const variable = sensitive.get(el) || category(el);
    if (variable) sensitive.set(el, variable);
    return variable;
  };
  // Shared classification for user demos and Agent history. It watches only
  // field metadata, never input values or keystrokes.
  const roots = new WeakSet();
  const metadata = new MutationObserver(records => {
    for (const r of records) {
      if (r.type === 'attributes') {
        const previous = category({type:r.attributeName==='type'?String(r.oldValue||'').toLowerCase():r.target.type,
          getAttribute:k=>k==='autocomplete'&&r.attributeName==='autocomplete'?r.oldValue:r.target.getAttribute(k)});
        if(previous) sensitive.set(r.target,previous);
        secret(r.target);
      }
      for(const n of r.addedNodes || []) if(n.nodeType===1) rememberMetadata(n);
    }
  });
  function rememberMetadata(root) {
    if (!root) return;
    if (root.nodeType === 9 || root.nodeType === 11) {
      if (roots.has(root)) return;
      roots.add(root);
      metadata.observe(root, { subtree: true, childList: true, attributes: true, attributeOldValue: true, attributeFilter: ['type', 'autocomplete'] });
      for (const el of root.querySelectorAll(FORM_SEL)) secret(el);
      const doc = root.nodeType === 9 ? root : root.ownerDocument || document;
      const walker = doc.createTreeWalker(root, 1);
      for (let el = walker.nextNode(); el; el = walker.nextNode()) if (el.shadowRoot) rememberMetadata(el.shadowRoot);
      return;
    }
    if (root.nodeType === 1) {
      if (root.matches?.(FORM_SEL)) secret(root);
      if (root.shadowRoot) rememberMetadata(root.shadowRoot);
      if (root.firstElementChild) {
        for (const el of root.querySelectorAll(FORM_SEL)) secret(el);
        const doc = root.ownerDocument || document;
        const walker = doc.createTreeWalker(root, 1);
        for (let el = walker.nextNode(); el; el = walker.nextNode()) if (el.shadowRoot) rememberMetadata(el.shadowRoot);
      }
    }
  }
  rememberMetadata(document);
  function recorder(document) {
  let session = '', listeners = [], observer = null, pending = null, drag = null, lastClick = null;
  let editing = null, before = new Map(), caused = false, changesTimer = null;
  let watchedRoots = new WeakSet(), seenEvents = new WeakSet();
  const observeOptions = { subtree: true, childList: true, attributes: true, attributeOldValue: true, characterData: true };
  const remember = root => {
    if (root.nodeType === 9 || root.nodeType === 11) {
      if (watchedRoots.has(root)) return;
      watchedRoots.add(root); observer.observe(root, observeOptions);
      if (root !== document) for (const [, name, fn] of listeners.filter(([owner]) => owner === document)) {
        root.addEventListener(name, fn, true); listeners.push([root, name, fn]);
      }
      for (const el of root.querySelectorAll(FORM_SEL)) secret(el);
      const walker = document.createTreeWalker(root, 1);
      for (let el = walker.nextNode(); el; el = walker.nextNode()) if (el.shadowRoot) remember(el.shadowRoot);
      return;
    }
    if (root.nodeType === 1) {
      if (root.matches?.(FORM_SEL)) secret(root);
      if (root.shadowRoot) remember(root.shadowRoot);
      if (root.firstElementChild) {
        for (const el of root.querySelectorAll(FORM_SEL)) secret(el);
        const walker = (root.ownerDocument || document).createTreeWalker(root, 1);
        for (let el = walker.nextNode(); el; el = walker.nextNode()) if (el.shadowRoot) remember(el.shadowRoot);
      }
    }
  };
  const target = el => globalThis.__loomAgent.demoTarget(el);
  const element = e => {
    const el = e.composedPath().find(n => n?.nodeType === 1);
    return el?.closest('button,a,input,textarea,select,[role],[contenteditable=true],[draggable=true]') || el;
  };
  const releaseTarget = e => {
    let el = document.elementFromPoint(e.clientX, e.clientY);
    while (el?.shadowRoot?.elementFromPoint) { const child = el.shadowRoot.elementFromPoint(e.clientX, e.clientY); if (!child || child === el) break; el = child; }
    return el?.closest('button,a,input,textarea,select,[role],[contenteditable=true],[draggable=true]') || el;
  };
  const send = step => {
    if (!session) return;
    globalThis.webkit.messageHandlers.loomDemo.postMessage({ session, token: globalThis.__loomFrame?.token, step });
  };
  const framesChanged = () => {
    globalThis.webkit.messageHandlers.loomDemo.postMessage({ session, token: globalThis.__loomFrame?.token, frames: true });
  };
  const flush = () => { if (pending) { send(pending); pending = null; } };
  const endEdit = () => { flush(); editing = null; };
  const keyOf = t => JSON.stringify([t.framePath, t.selectorPath]);
  const landmarks = () => {
    const out = new Map();
    for (const el of document.querySelectorAll('[role=alert],[role=status],dialog,[aria-modal=true]')) {
      if (!el.getClientRects().length) continue;
      const t = target(el);
      const text = String(el.textContent || '').trim().slice(0, 1000);
      if (t && (t.name || text)) out.set(el, { target: t, text });
    }
    return out;
  };
  const changes = () => {
    if (changesTimer !== null) { clearTimeout(changesTimer); changesTimer = null; }
    const after = landmarks();
    if (!caused) { before = after; return; }
    for (const [el, info] of after) if (!before.has(el) || before.get(el).text !== info.text) send({ action: 'wait', ...info, state: 'visible', optional: true });
    for (const [el, info] of before) if (!after.has(el)) send({ action: 'wait', ...info, state: 'hidden', optional: true });
    before = after;
  };
  const scheduleChanges = () => {
    if (changesTimer !== null) return;
    changesTimer = setTimeout(() => { changesTimer = null; if (session) changes(); }, 16);
  };
  const listen = (name, fn) => {
    const wrapped = e => { if (session && e.isTrusted && !seenEvents.has(e)) { seenEvents.add(e); fn(e); } };
    document.addEventListener(name, wrapped, true);
    listeners.push([document, name, wrapped]);
  };
  const act = step => { endEdit(); changes(); caused = true; send(step); };
  const finishDrag = (from, e) => {
    const el = releaseTarget(e), r = el?.getBoundingClientRect();
    act({ action: 'drag', target: from.target, to: target(el), offset: r ? [e.clientX - r.left, e.clientY - r.top] : undefined });
  };
  const api = {
    start(id) {
      if (session === id) return;
      api.stop(); session = id; before = landmarks();
      listen('click', e => {
        const el = element(e);
        if (!el || e.button !== 0) return;
        // Focus clicks on fields are represented by fill/select/check. The
        // final value is one step even when a field is edited repeatedly.
        if (el.matches('input:not([type=button]):not([type=submit]):not([type=reset]),textarea,select,[contenteditable=true]')) return;
        const t = target(el);
        if (e.detail === 2 && lastClick?.key === keyOf(t)) {
          endEdit(); send({ action: 'dblclick', target: t, replaces: lastClick.id }); lastClick = null; return;
        }
        const id = `click-${++editSeq}`;
        act({ action: 'click', target: t, eventId: id }); lastClick = { key: keyOf(t), id };
      });
      listen('contextmenu', e => act({ action: 'contextmenu', target: target(element(e)) }));
      listen('input', e => {
        const el = element(e);
        if (!el || el.matches('input[type=file],input[type=checkbox],input[type=radio],select')) return;
        if (editing !== el) { endEdit(); editing = el; editSeq++; }
        const variable = secret(el);
        // Do not even read the value in the sensitive branch.
        const text = variable ? `{{${variable}}}` : String(el.isContentEditable ? el.textContent : el.value);
        pending = { action: 'fill', target: target(el), text, secret: variable || undefined, edit: editSeq };
        caused = true;
        flush(); // Native merges updates with the same document/edit id.
      });
      listen('change', e => {
        const el = element(e);
        if (!el) return;
        if (el.matches('select')) {
          const variable = secret(el);
          act({ action: 'select', target: target(el), values: variable ? [`{{${variable}}}`] : [...el.selectedOptions].map(o => o.value), secret: variable || undefined });
        }
        else if (el.matches('input[type=checkbox],input[type=radio]')) act({ action: 'check', target: target(el), checked: el.checked });
        else if (el.matches('input[type=file]')) act({ action: 'upload', target: target(el), files: [...el.files].map(f => f.name) });
      });
      listen('focusout', endEdit);
      listen('keydown', e => {
        if (e.isComposing || ['Shift', 'Control', 'Alt', 'Meta'].includes(e.key)) return;
        const shortcut = e.ctrlKey || e.metaKey || e.altKey;
        if (!shortcut && !['Enter', 'Tab', 'Escape'].includes(e.key)) return;
        // Clipboard shortcuts are represented by their resulting final fill;
        // their key names are safe, while character keys in secrets are not.
        if (secret(element(e)) && !['Enter', 'Tab', 'Escape'].includes(e.key)) return;
        const key = [e.ctrlKey && 'Control', e.altKey && 'Alt', e.metaKey && 'Meta', e.shiftKey && 'Shift', e.key === ' ' ? 'Space' : e.key].filter(Boolean).join('+');
        act({ action: 'press', target: target(element(e)), key });
      });
      listen('pointerdown', e => {
        if (e.button !== 0) return;
        const root = element(e)?.getRootNode(); if (root?.nodeType === 11) remember(root);
        endEdit(); drag = { target: target(element(e)), x: e.clientX, y: e.clientY };
      });
      listen('pointerup', e => {
        if (!drag) return;
        const from = drag; drag = null;
        if (from.html5) return;
        if (Math.hypot(e.clientX - from.x, e.clientY - from.y) < 6) return;
        finishDrag(from, e);
      });
      listen('dragstart', e => { endEdit(); drag = { target: target(element(e)), html5: true }; });
      listen('drop', e => { if (drag) { const from = drag; drag = null; finishDrag(from, e); } });
      listen('load', e => { if (element(e)?.matches('iframe,frame')) framesChanged(); });
      observer = new MutationObserver(records => {
        let hasFrame = false;
        for (const r of records) {
          if (r.type === 'attributes' && (r.attributeName === 'type' || r.attributeName === 'autocomplete')) {
            const previous = category({ type: r.attributeName === 'type' ? String(r.oldValue || '').toLowerCase() : r.target.type,
              autocomplete: r.attributeName === 'autocomplete' ? r.oldValue : r.target.getAttribute('autocomplete') });
            if (previous) sensitive.set(r.target, previous);
            secret(r.target);
          }
          for (const n of r.addedNodes) {
            if (n.nodeType !== 1) continue;
            remember(n);
            if (!hasFrame && (n.localName === 'iframe' || n.localName === 'frame' || (n.firstElementChild && n.querySelector('iframe,frame')))) hasFrame = true;
          }
        }
        scheduleChanges();
        if (hasFrame) framesChanged();
      });
      remember(document);
      document.defaultView.addEventListener('pagehide', flush, { once: true, capture: true });
    },
    stop() {
      endEdit();
      if (changesTimer !== null) changes();
      for (const [owner, name, fn] of listeners) owner.removeEventListener(name, fn, true);
      listeners = []; observer?.disconnect(); observer = null;
      watchedRoots = new WeakSet();
      session = ''; before.clear(); drag = null; lastClick = null; caused = false;
    },
    flush,
  };
  return api;
  }
  const api = {
    secret,
    start(id, doc = document) {
      rememberMetadata(doc);
      let instance = documents.get(doc);
      if (!instance) { instance = recorder(doc); documents.set(doc, instance); }
      instance.start(id);
    },
    stop() {
      for (const instance of documents.values()) instance.stop();
      documents.clear();
    },
    flush() { for (const instance of documents.values()) instance.flush(); },
  };
  Object.defineProperty(globalThis, '__loomDemo', { value: Object.freeze(api) });
})();
