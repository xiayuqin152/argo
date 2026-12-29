// Loom browser automation glue (api.md v1.8, frames v1.42). Evaluated after
// playwright-injected.js in Loom's own WKContentWorld, so the page cannot see
// or patch it. The Mac shell calls globalThis.__loomAgent.<method>(...) through
// callAsyncJavaScript and turns the returned points into native NSEvents.
//
// One instance runs per frame document the Mac talks to (the main frame and
// every frame that reported itself through loom-frame.js). An instance owns
// its own document and the same-origin iframes below it that run no frame
// script ("local" frames: initial about:blank, document.write editors); every
// other iframe is a placeholder the Mac fills in from that frame's own
// instance. The Mac names all frames (ctx.prefix "f3"), so refs are unique per
// tab: e12 in the main frame, f3e12 in frame f3. Coordinates are this
// instance's viewport CSS pixels; the Mac maps them up through the parent
// frames. Only WebKit-supported APIs are used (WeakRef, elementsFromPoint,
// requestAnimationFrame, execCommand).
(() => {
  if (globalThis.__loomAgent) return;
  const InjectedScript = globalThis.__loomPW;
  const INTERACTIVE = new Set(['button', 'link', 'textbox', 'searchbox', 'checkbox', 'radio', 'combobox', 'listbox',
    'option', 'menuitem', 'menuitemcheckbox', 'menuitemradio', 'tab', 'switch', 'slider', 'spinbutton', 'treeitem']);
  // A snapshot taken again with at least this many lines, half of them the
  // same as last time, points at --diff.
  const REPEAT_MIN_LINES = 40, REPEAT_SAME_RATIO = 0.5;
  const injected = new WeakMap(); // window -> InjectedScript
  let browserName = 'webkit';
  // Local frames by their <iframe> element: key "k3" -> { element, parent key }.
  const localByElement = new WeakMap();
  const locals = new Map();
  let localSeq = 0;
  // External refs are element-scoped (the same element keeps its ref across
  // snapshot, find and diff) and document-scoped: the new document gets a new
  // __loomAgent instance, so an old ref is not in this map and fails instead of
  // silently pointing at a new element.
  const refBase = 100_000 + Math.floor(Math.random() * 800_000);
  let refSeq = 0;
  const refByElement = new WeakMap();
  const refInfo = new Map(); // ref -> { element: WeakRef, key, doc: WeakRef, locator? }
  let nextPruneAt = 20_000;
  let lastSnapshotRefs = [];
  const SNAPSHOT_CACHE_MAX = 8;
  const lastSnapshot = new Map(); // root key ('' or the root ref) -> full snapshot lines
  const lastInteractive = new Map(); // root key -> the last whole read of it listed interactive elements only
  const feedbackRecords = new Map();
  let feedbackSeq = 0;

  function setCapped(map, key, value, max = SNAPSHOT_CACHE_MAX) {
    if (map.has(key)) map.delete(key);
    map.set(key, value);
    while (map.size > max) {
      const oldest = map.keys().next().value;
      if (oldest === undefined) break;
      map.delete(oldest);
    }
  }

  function fail(code, message) {
    const err = new Error(message);
    err.loomCode = code;
    throw err;
  }

  function scriptFor(win) {
    let s = injected.get(win);
    if (!s) {
      s = new InjectedScript(win, {
        isUnderTest: false, sdkLanguage: 'javascript', testIdAttributeName: 'data-testid',
        stableRafCount: 1, browserName, isUtilityWorld: true, customEngines: [],
      });
      injected.set(win, s);
    }
    return s;
  }

  // ---- Frames ----

  // The index path of a window from the top ("0.2"); "" for the top. Works
  // across origins: parent, length and window[i] are cross-origin readable.
  function pathOf(win) {
    const out = [];
    let w = win;
    for (let depth = 0; w !== w.parent && depth < 64; depth++) {
      const p = w.parent;
      let index = -1;
      for (let i = 0; i < p.length; i++) {
        if (p[i] === w) { index = i; break; }
      }
      if (index < 0) return null;
      out.unshift(index);
      w = p;
    }
    return out.join('.');
  }

  function contentDocument(iframe) {
    try { const d = iframe.contentDocument; return d && d.documentElement ? d : null; } catch { return null; }
  }

  function localKey(iframe, parentKey) {
    let key = localByElement.get(iframe);
    if (!key) {
      key = 'k' + (++localSeq);
      localByElement.set(iframe, key);
    }
    locals.set(key, { element: new WeakRef(iframe), parent: parentKey });
    return key;
  }

  // The window of a local frame ("" is this instance's own window), or null
  // when its iframe went away or now shows another document.
  function localWindow(key) {
    if (!key) return window;
    const f = locals.get(key);
    const el = f && f.element.deref();
    if (!el || !el.isConnected || !contentDocument(el)) return null;
    if (f.parent && !localWindow(f.parent)) return null;
    return el.contentWindow;
  }

  // What an iframe is to this instance: a local frame it operates itself, a
  // remote frame with its own instance (the Mac lists their paths in
  // ctx.remote), or blocked (cross-origin and no frame script ran).
  function childOf(iframe, parentKey, remote) {
    let win = null;
    try { win = iframe.contentWindow; } catch { win = null; }
    if (!win) return { kind: 'empty' };
    const path = pathOf(win);
    if (path !== null && remote.has(path)) return { kind: 'remote', path };
    const doc = contentDocument(iframe);
    if (doc) return { kind: 'local', key: localKey(iframe, parentKey), url: doc.location.href, path };
    const sandbox = iframe.getAttribute('sandbox');
    return { kind: 'blocked', path, noScripts: sandbox !== null && !/\ballow-scripts\b/.test(sandbox) };
  }

  // Every <iframe> / <frame> under root, descending through open shadow roots
  // and assigned <slot> elements in the same tree order as Playwright's
  // ariaSnapshot traversal.
  function queryFramesDeep(root) {
    const out = [];
    const seen = new Set();
    const visit = (node) => {
      if (!node || seen.has(node)) return;
      seen.add(node);
      if (node.nodeType === 1) {
        if (node.localName === 'iframe' || node.localName === 'frame') {
          out.push(node);
          return;
        }
        const assigned = node.localName === 'slot' && typeof node.assignedNodes === 'function' ? node.assignedNodes() : [];
        if (assigned.length) {
          for (const child of assigned) if (child.nodeType === 1) visit(child);
          return;
        }
      }
      for (let child = node.firstElementChild; child; child = child.nextElementSibling) {
        if (!child.assignedSlot) visit(child);
      }
      if (node.shadowRoot) {
        for (let child = node.shadowRoot.firstElementChild; child; child = child.nextElementSibling) {
          visit(child);
        }
      }
    };
    visit(root);
    return out;
  }

  // The <iframe> element of win[index] inside win's document (same origin).
  function iframeAt(win, index) {
    let child, doc;
    try { child = win[index]; doc = win.document; } catch { return null; }
    if (!child || !doc) return null;
    for (const el of queryFramesDeep(doc)) {
      try { if (el.contentWindow === child) return el; } catch { /* detached */ }
    }
    return null;
  }

  // Where a frame's viewport starts inside its parent's viewport, and its
  // scale (CSS transforms on the iframe, or a zoomed child document): parent
  // pixels per child pixel.
  function frameMap(iframe, childWidth, childHeight) {
    const r = iframe.getBoundingClientRect();
    const cs = iframe.ownerDocument.defaultView.getComputedStyle(iframe);
    const sx = iframe.offsetWidth ? r.width / iframe.offsetWidth : 1;
    const sy = iframe.offsetHeight ? r.height / iframe.offsetHeight : 1;
    const left = (iframe.clientLeft + parseFloat(cs.paddingLeft || '0')) * sx;
    const top = (iframe.clientTop + parseFloat(cs.paddingTop || '0')) * sy;
    const width = (iframe.clientWidth - parseFloat(cs.paddingLeft || '0') - parseFloat(cs.paddingRight || '0')) * sx;
    const height = (iframe.clientHeight - parseFloat(cs.paddingTop || '0') - parseFloat(cs.paddingBottom || '0')) * sy;
    const content = { x: r.left + left, y: r.top + top, width, height };
    const rawKx = childWidth > 0 ? width / childWidth : sx;
    const rawKy = childHeight > 0 ? height / childHeight : sy;
    const kx = Number.isFinite(rawKx) && rawKx > 0 ? rawKx : 1;
    const ky = Number.isFinite(rawKy) && rawKy > 0 ? rawKy : 1;
    return { content, kx, ky };
  }

  const positiveScale = (v) => (Number.isFinite(v) && v > 0 ? v : 1);

  const mapPoint = (m, x, y) => ({ x: m.content.x + x * m.kx, y: m.content.y + y * m.ky });
  const mapRect = (m, r) => ({ x: m.content.x + r.x * m.kx, y: m.content.y + r.y * m.ky, width: r.width * m.kx, height: r.height * m.ky });
  const viewRect = (win) => ({ x: 0, y: 0, width: win.innerWidth, height: win.innerHeight });
  function intersect(a, b) {
    const x = Math.max(a.x, b.x), y = Math.max(a.y, b.y);
    const w = Math.min(a.x + a.width, b.x + b.width) - x, h = Math.min(a.y + a.height, b.y + b.height) - y;
    return { x, y, width: Math.max(0, w), height: Math.max(0, h) };
  }

  // Geometric fallback when display sleep / window occlusion suspends WebKit's
  // VSync rendering ticks and IntersectionObserver does not deliver entries.
  // Preserves fixed-element escape from scrollports and absolute containing blocks.
  function fallbackIntersectionRect(el, win) {
    const doc = el.ownerDocument;
    const r = el.getBoundingClientRect();
    let clip = intersect({ x: r.left, y: r.top, width: r.width, height: r.height }, viewRect(win));
    let pos = win.getComputedStyle(el).position;
    const parentOf = (node) => node.parentElement || (node.getRootNode && node.getRootNode().host) || null;
    for (let p = parentOf(el); p && p !== doc.documentElement && p !== doc.body && clip.width > 0 && clip.height > 0; p = parentOf(p)) {
      const cs = win.getComputedStyle(p);
      const createsFixedCB = (cs.transform && cs.transform !== 'none')
        || (cs.perspective && cs.perspective !== 'none')
        || (cs.filter && cs.filter !== 'none')
        || /\b(paint|layout|strict|content)\b/.test(cs.contain || '');
      if (pos === 'fixed' && !createsFixedCB) continue;
      if (pos === 'absolute' && cs.position === 'static' && !createsFixedCB) continue;
      if (/(hidden|clip|scroll|auto)/.test(`${cs.overflowX} ${cs.overflowY}`)) {
        const pr = p.getBoundingClientRect();
        const sx = p.offsetWidth > 0 ? pr.width / p.offsetWidth : 1;
        const sy = p.offsetHeight > 0 ? pr.height / p.offsetHeight : 1;
        clip = intersect(clip, {
          x: pr.left + p.clientLeft * sx,
          y: pr.top + p.clientTop * sy,
          width: p.clientWidth * sx,
          height: p.clientHeight * sy,
        });
      }
      pos = cs.position;
    }
    return clip;
  }

  // The browser computes scrollport/transform/fixed-position clipping.
  // Hand-built ancestor rectangles wrongly clip fixed descendants that
  // escape a scrollport (real drawers commonly use this layout); when
  // WebKit pauses VSync updates (locked/asleep display or occluded window),
  // fall back after 80 ms instead of failing with a 1 s timeout.
  function intersectionRect(el) {
    const win = el.ownerDocument.defaultView;
    if (!win) return Promise.resolve({ x: 0, y: 0, width: 0, height: 0 });
    return new Promise((resolve) => {
      let settled = false;
      const observer = new win.IntersectionObserver(entries => {
        if (settled) return;
        settled = true;
        const r = entries[0].intersectionRect;
        clearTimeout(timer); observer.disconnect();
        resolve({ x: r.x, y: r.y, width: r.width, height: r.height });
      }, { root: el.ownerDocument });
      const timer = setTimeout(() => {
        if (settled) return;
        settled = true;
        observer.disconnect();
        resolve(fallbackIntersectionRect(el, win));
      }, 80);
      observer.observe(el);
    });
  }

  // The local <iframe> chain from this instance's document down to a key.
  function localChain(key) {
    const chain = [];
    while (key) {
      const f = locals.get(key);
      const el = f && f.element.deref();
      if (!el || !el.isConnected || !contentDocument(el)) fail('frame_reloaded', '所在的 iframe 已重新加载或已移除，请重新 snapshot');
      chain.unshift(el);
      key = f.parent;
    }
    return chain;
  }

  // Maps of each local level, top first, plus the visible part of the
  // innermost frame's viewport in this instance's coordinates.
  function localMaps(key) {
    const maps = [];
    let clip = viewRect(window);
    let outer = null;
    for (const el of localChain(key)) {
      const win = el.contentWindow;
      let m = frameMap(el, win.innerWidth, win.innerHeight);
      if (outer) m = { content: mapRect(outer, m.content), kx: m.kx * outer.kx, ky: m.ky * outer.ky };
      const visible = fallbackIntersectionRect(el, el.ownerDocument.defaultView);
      clip = intersect(clip, m.content);
      clip = intersect(clip, outer ? mapRect(outer, visible) : visible);
      maps.push(m);
      outer = m;
    }
    return { maps, clip, outer };
  }

  function toInstance(key, r) {
    if (!key) return r;
    const { outer } = localMaps(key);
    return mapRect(outer, r);
  }

  function refFor(el, prefix, key) {
    let ref = refByElement.get(el);
    if (ref) return ref;
    ref = `${prefix || ''}e${refBase + (++refSeq)}`;
    refByElement.set(el, ref);
    try { globalThis.__loomDemo?.secret?.(el); } catch { /* ignore */ }
    refInfo.set(ref, { element: new WeakRef(el), key, doc: new WeakRef(el.ownerDocument) });
    if (refInfo.size > nextPruneAt) {
      for (const [k, v] of refInfo) if (!v.element.deref()) refInfo.delete(k);
      nextPruneAt = Math.max(20_000, refInfo.size * 2);
    }
    return ref;
  }

  // Accepts "e12", "@e12", "ref=e12", "f3e12".
  function parseRef(ref) {
    const m = /^(?:@|ref=)?((?:f\d+)?)e\d+$/.exec(String(ref || '').trim());
    if (!m) fail('usage', `不是有效的元素引用：${ref}（应为 e12、@e12、f3e12 或 ref=e12）`);
    return String(ref).trim().replace(/^@|^ref=/, '');
  }

  // quiet: the caller may still relocate the ref (click/hover), so do not
  // build the recovery hint for an error it is about to replace.
  function find(ref, quiet = false) {
    const id = parseRef(ref);
    const info = refInfo.get(id);
    if (!info) fail('not_found', `找不到 ${id}：先执行 snapshot 或 find（旧文档/旧快照的 ref 已失效）`);
    const el = info.element.deref();
    const win = localWindow(info.key);
    if (info.key && (!win || win.document !== info.doc.deref())) {
      const f = locals.get(info.key);
      const frame = f && f.element.deref();
      fail('frame_reloaded', frame && frame.isConnected ? `@${id} 所在的 iframe 已重新加载，请重新 snapshot` : `@${id} 所在的 iframe 已移除，请重新 snapshot`);
    }
    if (!el || !el.isConnected) fail('not_found', `找不到 ${id}：页面已变化，请重新 snapshot${quiet ? '' : recoveryText(id, info)}`);
    return { el, key: info.key, ref: id, s: scriptFor(win) };
  }

  function rememberLocator(ref, el, root, fallback, overwrite = false, knownName) {
    const info = refInfo.get(ref);
    if (!info || (info.locator && !overwrite)) return;
    const s = scriptFor(el.ownerDocument.defaultView);
    const role = s.utils.getAriaRole(el);
    const name = !role ? '' : knownName !== undefined ? knownName : s.utils.getElementAccessibleName(el, false);
    const query = fallback?.testId ? { testId: fallback.testId }
      : role && name ? { role, name, exact: true }
        : fallback?.text && fallback.exact ? { text: fallback.text, exact: true } : null;
    if (!root && info.locator?.root) root = info.locator.root;
    if (query) info.locator = { query, named: role && name ? { role, name, exact: true } : null, root: root && parseRef(root) !== ref ? parseRef(root) : null };
  }

  // `named.single`: the control's exact role+name was the only one in its
  // document when the ref was issued. Only such a ref may be relocated
  // document-wide (see relocate): with twins, "the one left" after a removal
  // is not the control the Agent meant.
  function markSingle(ref, single) {
    const named = refInfo.get(ref)?.locator?.named;
    if (named) named.single = single;
  }
  function markUnique(s, el, ref) {
    const named = refInfo.get(ref)?.locator?.named;
    if (!named) return;
    try { named.single = s.querySelectorAll(s.parseSelector(queryFor(named)), el.ownerDocument).length === 1; } catch { named.single = false; }
  }
  // A whole-document snapshot sees every twin: count role+name over its refs.
  function markSingles(refs) {
    const key = n => n.role + '\u0000' + n.name, count = new Map();
    for (const ref of refs) { const n = refInfo.get(ref)?.locator?.named; if (n) count.set(key(n), (count.get(key(n)) || 0) + 1); }
    for (const ref of refs) { const n = refInfo.get(ref)?.locator?.named; if (n) n.single = count.get(key(n)) === 1; }
  }

  function semanticScope(el, boundary) {
    if (el === boundary) return null;
    // Snapshot ancestors have already been represented before their children.
    // Reuse that named semantic context, without inventing library selectors.
    for (let p = el.parentElement; p && p !== boundary; p = p.parentElement) {
      const ref = refByElement.get(p), info = refInfo.get(ref);
      if (info?.locator?.named && info.doc.deref() === el.ownerDocument) return ref;
    }
    return boundary ? refByElement.get(boundary) : null;
  }

  const POPUP_ROLES = '[role=dialog],[role=alertdialog],dialog[open],[aria-modal=true]';
  function visibleNow(s, el) { try { return el.isConnected && s.elementState(el, 'visible').matches; } catch { return false; } }
  const shortText = (text, n) => String(text || '').replace(/\s+/g, ' ').trim().slice(0, n);

  // A control the Agent can act on next, with a ref it can use at once.
  function candidateOf(s, el, prefix, key, unique = false) {
    const ref = refFor(el, prefix, key);
    const role = s.utils.getAriaRole(el), name = s.utils.getElementAccessibleName(el, false);
    rememberLocator(ref, el, semanticScope(el, null), undefined, false, name);
    if (unique) markUnique(s, el, ref);
    return { ref, role: role || el.localName, name: shortText(name, 60) };
  }
  function collectButtons(s, scope, prefix, key, limit = 4) {
    const buttons = [];
    for (const b of visibleAll(scope, BUTTON_SELECTOR, s)) {
      const c = candidateOf(s, b, prefix, key, true);
      if (!c.name) continue;
      buttons.push({ ref: c.ref, name: c.name });
      if (buttons.length >= limit) break;
    }
    return buttons;
  }
  const candidateLine = c => `  - ${c.role}${c.name ? ' ' + JSON.stringify(c.name) : ''} [ref=${c.ref}]`;

  // What is on the page where a stale ref used to be: the controls with the
  // same role and name (or, when none, a similar name), and a small snapshot
  // of the ref's named scope or the open dialog. Read-only: nothing is acted
  // on, and each line carries a ref that works right away.
  function recoveryText(id, info, lead = '') {
    try {
      const win = localWindow(info.key);
      if (!win || win.document !== info.doc.deref()) return '';
      const doc = win.document, s = scriptFor(win), key = info.key;
      const prefix = /^f\d+/.exec(id)?.[0] || '';
      const named = info.locator?.named;
      const out = [];
      if (named) {
        let found = Array.from(s.querySelectorAll(s.parseSelector(queryFor(named)), doc));
        let kind = '同名';
        if (!found.length) {
          const want = named.name.toLowerCase();
          found = Array.from(s.querySelectorAll(s.parseSelector(`internal:role=${named.role}`), doc)).slice(0, 300).filter(el => {
            const n = shortText(s.utils.getElementAccessibleName(el, false), 200).toLowerCase();
            return n && (n.includes(want) || want.includes(n));
          });
          kind = '名称相近';
        }
        if (found.length) {
          out.push(`${lead}页面上现有${kind}控件（${found.length > 5 ? `共 ${found.length} 个，列前 5 个；` : ''}未操作，用其中的 ref 重新 click/fill）：`);
          for (const el of found.slice(0, 5)) out.push(candidateLine(candidateOf(s, el, prefix, key)));
        } else {
          out.push(`${lead}页面上已没有 ${named.role}「${shortText(named.name, 60)}」。`);
        }
      }
      // The ref's own named scope when it is still there, else the open dialog.
      let scope = null, label = '';
      const rootRef = info.locator?.root;
      const rootEl = rootRef && refInfo.get(rootRef)?.element.deref();
      if (rootEl?.isConnected && rootEl.ownerDocument === doc) { scope = rootEl; label = `@${rootRef} 范围`; }
      else {
        const dialogs = Array.from(doc.querySelectorAll(POPUP_ROLES)).filter(el => visibleNow(s, el));
        if (dialogs.length) { scope = dialogs[dialogs.length - 1]; label = '当前对话框'; }
      }
      if (scope) {
        const lines = interactiveLines(documentLines({ key, prefix, remote: [] }, scope).lines);
        if (lines.length) out.push(`局部快照（${label}，${lines.length > 25 ? `共 ${lines.length} 个可操作元素，列前 25 个` : `${lines.length} 个可操作元素`}）：`, ...lines.slice(0, 25).map(l => '  ' + l));
      }
      return out.length ? '\n' + out.join('\n') : '';
    } catch { return ''; }
  }

  function withRecovery(err, id, info, lead = '') {
    err.message += recoveryText(id, info, lead);
    return err;
  }

  // ---- What an action changed (efficiency: the reply replaces the follow-up snapshot) ----
  // Passive reading never collects what the user or the Agent typed: text
  // under inputs, selects and editing hosts is skipped; a password-like
  // field's value is never reported.
  const ITEM_ROLES = '[role=option],[role=menuitem],[role=menuitemcheckbox],[role=menuitemradio],[role=treeitem]';
  const FIELD_SELECTOR = 'input:not([type=hidden]):not([type=submit]):not([type=button]),textarea,select,[role=textbox],[role=combobox],[role=searchbox],[role=checkbox],[role=radio],[role=switch],[role=spinbutton],[role=slider],[contenteditable=true]';
  const BUTTON_SELECTOR = 'button,[role=button],input[type=submit],input[type=button]';
  const EFFECT_SCAN = 600;

  function plainText(doc, target) {
    const parts = [], walk = doc.createTreeWalker(target, 4);
    while (walk.nextNode()) {
      if (!walk.currentNode.parentElement?.closest('input,textarea,select,[contenteditable],script,style')) parts.push(walk.currentNode.textContent);
    }
    return parts.join(' ');
  }

  const visibleAll = (doc, selector, s) => Array.from(doc.querySelectorAll(selector)).slice(0, EFFECT_SCAN).filter(el => visibleNow(s, el));

  function activeInvalid(doc) {
    const el = doc.activeElement;
    try { return el && el !== doc.body && el.matches?.(':invalid') ? el : null; } catch { return null; }
  }

  // Controls whose state is worth reporting when an action changes it.
  const CHANGE_SELECTOR = FIELD_SELECTOR + ',[aria-expanded],[aria-pressed],[aria-checked]';

  // What the page shows of a control, as one comparable string.
  function fieldSignature(el) {
    const tag = el.localName, type = String(el.type || '').toLowerCase();
    let value = '';
    if (tag === 'select') value = Array.from(el.selectedOptions).map(o => o.value).join('\u0001');
    else if (tag === 'input' && (type === 'checkbox' || type === 'radio')) value = el.checked ? '1' : '0';
    else if (tag === 'input' || tag === 'textarea') value = el.value;
    else if (el.isContentEditable || el.getAttribute('role') === 'combobox') value = el.innerText || '';
    const a = name => el.getAttribute(name) ?? '';
    return [String(value).slice(0, 500), a('aria-checked'), a('aria-expanded'), a('aria-pressed'), a('aria-invalid'), a('aria-valuenow'), a('aria-valuetext'), el.disabled ? 'd' : ''].join('|');
  }

  function effectBaseline(win) {
    const doc = win.document, s = scriptFor(win);
    const fields = new Map();
    for (const el of Array.from(doc.querySelectorAll(CHANGE_SELECTOR)).slice(0, EFFECT_SCAN)) fields.set(el, fieldSignature(el));
    return { dialogs: new Set(visibleAll(doc, POPUP_ROLES, s)), items: new Set(visibleAll(doc, ITEM_ROLES, s)), invalid: new Set(visibleAll(doc, '[aria-invalid=true]', s)), activeInvalid: activeInvalid(doc), fields };
  }

  const accName = (s, el, n = 60) => shortText(s.utils.getElementAccessibleName(el, false), n);

  function dialogInfo(s, el, doc, prefix, key) {
    const role = el.localName === 'dialog' ? 'dialog' : el.getAttribute('role') || 'dialog';
    let name = accName(s, el, 80);
    if (!name) name = shortText(el.querySelector('h1,h2,h3,h4,h5,h6,[role=heading]')?.textContent, 80);
    const info = { role, name, text: shortText(plainText(doc, el), 160) };
    // A custom combobox is often a role=combobox wrapper around a readonly input: list the wrapper once.
    const outer = [];
    for (const f of visibleAll(el, FIELD_SELECTOR, s)) if (!outer.some(o => o.contains(f))) outer.push(f);
    const fields = outer.slice(0, 6).map(f => {
      const c = candidateOf(s, f, prefix, key, true);
      if (f.required || f.getAttribute('aria-required') === 'true') c.required = true;
      return c;
    });
    if (fields.length) info.fields = fields;
    const buttons = collectButtons(s, el, prefix, key, 4);
    if (buttons.length) info.buttons = buttons;
    return info;
  }

  // The message a field's markup ties to it: aria-errormessage, else aria-describedby.
  function fieldMessage(el, doc) {
    for (const attr of ['aria-errormessage', 'aria-describedby']) {
      for (const id of (el.getAttribute(attr) || '').split(/\s+/).filter(Boolean)) {
        const m = doc.getElementById(id);
        const text = m && shortText(plainText(doc, m), 120);
        if (text) return text;
      }
    }
    return '';
  }

  function stateInfo(s, el) {
    const target = s.retarget(el, 'follow-label') || el;
    const out = { role: s.utils.getAriaRole(target) || target.localName, name: accName(s, target, 80) };
    const tag = target.localName, type = String(target.type || '').toLowerCase();
    const ac = String(target.getAttribute?.('autocomplete') || '');
    if ((tag === 'input' && ['password', 'hidden', 'file'].includes(type)) || /password|one-time-code|cc-/.test(ac)) out.masked = true;
    else if (tag === 'select') out.selected = Array.from(target.selectedOptions).slice(0, 5).map(o => shortText(o.label || o.textContent, 60));
    else if (tag === 'input' && (type === 'checkbox' || type === 'radio')) { /* the state is `checked` below */ }
    else if (tag === 'input' || tag === 'textarea') out.value = shortText(target.value, 200);
    else if (target.isContentEditable) out.value = shortText(target.innerText, 200);
    else if (['combobox', 'listbox', 'textbox', 'searchbox', 'spinbutton', 'slider'].includes(out.role)) {
      const v = target.getAttribute('aria-valuetext') ?? target.getAttribute('aria-valuenow') ?? (out.role === 'combobox' || out.role === 'listbox' ? shortText(target.innerText, 80) : '');
      if (v !== '' && v !== null) out.value = v;
    }
    if (['checkbox', 'radio', 'switch', 'menuitemcheckbox', 'menuitemradio'].includes(out.role)) {
      try { out.checked = !!s.elementState(target, 'checked').matches; } catch { /* not checkable */ }
    }
    for (const [attribute, name] of [['aria-expanded', 'expanded'], ['aria-pressed', 'pressed'], ['aria-selected', 'selected'], ['aria-current', 'current']]) {
      const v = target.getAttribute(attribute);
      if (v === null || (name === 'current' && v === 'false')) continue;
      out[name] = v === 'true' ? true : v === 'false' ? false : v;
    }
    if (target.getAttribute('aria-invalid') === 'true') out.invalid = true;
    try { if (!s.elementState(target, 'enabled').matches) out.disabled = true; } catch { /* no enabled state */ }
    return out;
  }

  // Re-query the original document and semantic scope; failing that (and only
  // for a ref with no scope and no twin, see markSingle) the whole document
  // for the one control with the ref's exact role and accessible name. Never
  // use position/CSS to guess among repeated controls: several matches stop
  // the command and are listed instead.
  function relocate(ref) {
    const id = parseRef(ref), info = refInfo.get(id);
    try {
      return relocateInScope(id, info);
    } catch (e) {
      // A ref that already took a committed write, a changed document and
      // usage errors are never recovered; only "nothing found in scope". A
      // consumed ref still gets the live same-name controls listed, so the
      // Agent can choose one on purpose (a second submit is its decision).
      if (e.loomCode !== 'not_found') throw e;
      if (e.noRecover) throw withRecovery(e, id, info);
      const named = info.locator?.named;
      const win = localWindow(info.key);
      if (!named || !win || win.document !== info.doc.deref()) throw withRecovery(e, id, info);
      // Document-wide only for a control that had no named scope and no twin
      // when the ref was issued: a scoped ref means "inside X", and a twin
      // left over after a removal is somebody else's control.
      if (info.locator.root || named.single !== true) throw withRecovery(e, id, info);
      const s = scriptFor(win);
      let matches;
      try { matches = Array.from(s.querySelectorAll(s.parseSelector(queryFor(named)), win.document)); } catch { throw withRecovery(e, id, info); }
      if (matches.length !== 1) throw withRecovery(e, id, info, matches.length > 1 ? `按 role/name 全页匹配 ${matches.length} 个同名控件，未操作；` : '');
      const to = refFor(matches[0], /^f\d+/.exec(id)?.[0] || '', info.key);
      if (refInfo.get(to).used) throw e;
      refInfo.get(to).locator = info.locator;
      return { from: id, to, role: named.role, name: named.name, locator: queryFor(named), via: 'role+name' };
    }
  }

  function relocateInScope(id, info) {
    const used = () => { const err = new Error(`@${id} 已提交过写操作，不重定位；下一步：argo-cli browser snapshot --max 80`); err.loomCode = 'not_found'; err.noRecover = true; throw err; };
    if (info.used) used();
    const resolve = (key, seen = new Set()) => {
      const entry = refInfo.get(key);
      if (!entry || seen.has(key)) fail('not_found', '重定位缺少原语义范围；请重新 snapshot');
      seen.add(key);
      const win = localWindow(entry.key), doc = entry.doc.deref();
      if (!win || win.document !== doc) fail('frame_reloaded', '重定位所在文档已变化；请重新 snapshot');
      const current = entry.element.deref();
      if (current?.isConnected) {
        if (current.ownerDocument !== doc) fail('frame_reloaded', '重定位所在文档已变化；请重新 snapshot');
        if (entry.locator) {
          const root = entry.locator.root ? resolve(entry.locator.root, seen) : doc;
          const s = scriptFor(win), matches = s.querySelectorAll(s.parseSelector(queryFor(entry.locator.named || entry.locator.query)), root);
          if (matches.length !== 1 || matches[0] !== current) fail('not_found', '重定位作用域不唯一；下一步：argo-cli browser snapshot --max 80');
        }
        return current;
      }
      if (entry.used) used();
      const loc = entry.locator;
      if (!loc) fail('not_found', '重定位缺少可访问名称或精确查询；请重新 snapshot');
      const root = loc.root ? resolve(loc.root, seen) : doc;
      const s = scriptFor(win), matches = s.querySelectorAll(s.parseSelector(queryFor(loc.named || loc.query)), root);
      if (matches.length !== 1) fail('not_found', `重定位在原语义范围匹配 ${matches.length} 个元素；请重新 snapshot`);
      return matches[0];
    };
    // Resolving a named scope anchor may search its document. The target
    // itself must always be searched inside a concrete local element scope.
    const doc = info.doc.deref(), win = localWindow(info.key), s = scriptFor(win);
    const root = info.locator.root ? resolve(info.locator.root) : fail('not_found', `@${id} 缺少具名或显式局部范围，不重定位；下一步：argo-cli browser snapshot --max 80，再 find --root @范围`);
    if (root === doc.body || root === doc.documentElement) fail('not_found', '整个文档不能作为重定位范围；下一步：argo-cli browser snapshot --max 80，再 find --root @局部范围');
    const matches = s.querySelectorAll(s.parseSelector(queryFor(info.locator.query)), root);
    if (matches.length !== 1) fail('not_found', `重定位在原语义范围匹配 ${matches.length} 个元素；请重新 snapshot`);
    const el = matches[0];
    const to = refFor(el, /^f\d+/.exec(id)?.[0] || '', info.key);
    if (refInfo.get(to).used) used();
    refInfo.get(to).locator = info.locator;
    return { from: id, to, role: s.utils.getAriaRole(el) || '', name: s.utils.getElementAccessibleName(el, false), locator: queryFor(info.locator.query) };
  }

  function box(el, key) {
    const rects = Array.from(el.getClientRects()).filter(r => r.width > 0 && r.height > 0);
    if (!rects.length) return null;
    const r = rects[0];
    return toInstance(key, { x: r.left, y: r.top, width: r.width, height: r.height });
  }

  function rectKey(el) {
    const r = el.getBoundingClientRect();
    return `${r.left},${r.top},${r.width},${r.height}`;
  }

  // One animation frame; a throttled hidden page still advances on the timer.
  const nextFrame = () => new Promise(resolve => {
    let done = false;
    const fin = () => { if (!done) { done = true; resolve(); } };
    requestAnimationFrame(fin);
    setTimeout(fin, 50);
  });

  // Stable = the bounding box is the same in two consecutive frames.
  async function stable(el) {
    await nextFrame();
    const a = rectKey(el);
    await nextFrame();
    return el.isConnected && rectKey(el) === a;
  }

  function inViewport(el, key) {
    const b = box(el, key);
    if (!b) return false;
    return b.x >= 0 && b.y >= 0 && b.x + b.width <= innerWidth && b.y + b.height <= innerHeight;
  }

  // Every candidate click point inside the visible parts of the element,
  // through every frame viewport on the way and inside `clip` (the part of
  // this instance's viewport the parent frames show; the Mac passes it for
  // remote frames). The first point is the center of the first visible part.
  function clickCandidates(el, key, clip) {
    const rects = Array.from(el.getClientRects()).filter(r => r.width > 0 && r.height > 0);
    let visible = viewRect(window);
    if (clip) visible = intersect(visible, clip);
    let outer = null;
    if (key) {
      const l = localMaps(key);
      visible = intersect(visible, l.clip);
      outer = l.outer;
    }
    const parts = [];
    for (const r of rects) {
      const mapped = outer ? mapRect(outer, { x: r.left, y: r.top, width: r.width, height: r.height })
        : { x: r.left, y: r.top, width: r.width, height: r.height };
      const b = intersect(visible, mapped);
      if (b.width >= 1 && b.height >= 1) parts.push({ b, width: r.width, height: r.height });
    }
    const out = [];
    const seen = new Set();
    const fracs = [0.5, 0.25, 0.75, 0.1, 0.9];
    for (const { b, width, height } of parts) {
      for (const fy of fracs) {
        for (const fx of fracs) {
          const x = b.x + b.width * fx, y = b.y + b.height * fy;
          const key2 = `${x.toFixed(2)},${y.toFixed(2)}`;
          if (seen.has(key2)) continue;
          seen.add(key2);
          out.push({ x, y, width, height });
        }
      }
    }
    return out;
  }

  function hitElementAt(doc, x, y) {
    let e = null;
    try { e = doc.elementFromPoint(x, y); } catch { return null; }
    while (e && e.shadowRoot) {
      let inner = null;
      try { inner = e.shadowRoot.elementFromPoint(x, y); } catch { inner = null; }
      if (!inner || inner === e) break;
      e = inner;
    }
    return e;
  }

  // Cross-layer iframe hit: a point outside the parent viewport, or outside
  // the iframe's clipped visible rect (ancestor overflow) whose hit element is
  // an ancestor of the iframe, is not a floating overlay. Inside the visible
  // rect (or a sibling/pseudo-element/modal hit) still counts as covered.
  function iframeHitAllowed(el, s, px, py) {
    const hit = hitElementAt(s.document, px, py);
    if (!hit) return { allowed: true, hit: null };
    const visible = fallbackIntersectionRect(el, el.ownerDocument.defaultView || s.window);
    const inside = visible.width > 0 && visible.height > 0
      && px >= visible.x && px < visible.x + visible.width
      && py >= visible.y && py < visible.y + visible.height;
    if (!inside && containsDeep(hit, el)) return { allowed: true, hit };
    return { allowed: false, hit };
  }

  // Hit target at a point of this instance's viewport must be the element or
  // its descendant, through every local frame on the way (Playwright
  // expectHitTarget). Only the cross-layer iframe container check allows
  // ancestor-overflow clipping; the final target is always strict.
  function hitCheck(el, key, x, y) {
    let s = scriptFor(window);
    let px = x, py = y;
    for (const f of localChain(key)) {
      const r = s.expectHitTarget({ x: px, y: py }, f);
      if (r !== 'done') {
        const { allowed, hit } = iframeHitAllowed(f, s, px, py);
        if (allowed) return null;
        return { description: r.hitTargetDescription, hit, x: px, y: py };
      }
      const win = f.contentWindow;
      const m = frameMap(f, win.innerWidth, win.innerHeight);
      px = (px - m.content.x) / positiveScale(m.kx);
      py = (py - m.content.y) / positiveScale(m.ky);
      s = scriptFor(win);
    }
    const target = s.retarget(el, 'button-link') || el;
    const r = s.expectHitTarget({ x: px, y: py }, target);
    if (r === 'done') return null;
    return { description: r.hitTargetDescription, hit: hitElementAt(s.document, px, py), x: px, y: py };
  }

  // A sticky element, or a fixed header/footer bar, covering the target. A
  // modal dialog/popover/backdrop is never treated as a bar: its coverage is
  // a real blocker and must stay reported as covered.
  function coveringBar(hit) {
    let e = hit && hit.hit;
    if (!e || e.nodeType !== 1) return null;
    const doc = e.ownerDocument;
    const win = doc.defaultView;
    const parentOf = (node) => node.parentElement || (node.getRootNode && node.getRootNode().host) || null;
    for (let anc = e; anc && anc.nodeType === 1; anc = parentOf(anc)) {
      if (anc === doc.documentElement || anc === doc.body) break;
      if (anc.matches && anc.matches('dialog,[popover],[role="dialog"],[role="alertdialog"],[aria-modal="true"]')) return null;
    }
    for (let cur = e; cur && cur.nodeType === 1; cur = parentOf(cur)) {
      if (cur === doc.documentElement || cur === doc.body) return null;
      const cs = win.getComputedStyle(cur);
      if (cs.position !== 'sticky' && cs.position !== 'fixed') continue;
      if (cs.position === 'sticky') return cur;
      const r = cur.getBoundingClientRect();
      const vw = win.innerWidth || doc.documentElement.clientWidth || 1;
      const vh = win.innerHeight || doc.documentElement.clientHeight || 1;
      const wide = r.width >= vw * 0.5;
      const edge = r.top <= 1 || r.bottom >= vh - 1;
      const thin = r.height <= vh * 0.5;
      return wide && edge && thin ? cur : null;
    }
    return null;
  }

  function scrollableAncestors(el) {
    const out = [];
    const doc = el.ownerDocument;
    const parentOf = (node) => node.parentElement || (node.getRootNode && node.getRootNode().host) || null;
    for (let p = parentOf(el); p && p.nodeType === 1 && p !== doc.documentElement && p !== doc.body; p = parentOf(p)) {
      const win = p.ownerDocument.defaultView;
      const cs = win.getComputedStyle(p);
      const y = /(auto|scroll|overlay)/.test(cs.overflowY) && p.scrollHeight > p.clientHeight + 1;
      const x = /(auto|scroll|overlay)/.test(cs.overflowX) && p.scrollWidth > p.clientWidth + 1;
      if (x || y) out.push(p);
    }
    return out;
  }

  // The iframe element of child `slot` under the local frame at `rel` (index
  // path from this window through local frames), with the map of every
  // level, top first.
  function frameAt(rel, slot) {
    let win = window;
    const levels = [];
    for (const index of [...rel, slot]) {
      const el = iframeAt(win, index);
      if (!el) fail('frame_reloaded', 'iframe 已移除或已重新加载，请重新 snapshot');
      levels.push(el);
      if (levels.length <= rel.length) {
        if (!contentDocument(el)) fail('frame_reloaded', 'iframe 已变化，请重新 snapshot');
        win = el.contentWindow;
      }
    }
    return levels;
  }

  const STATES = {
    click: ['visible', 'enabled', 'stable', 'hit'],
    hover: ['visible', 'stable', 'hit'],
    fill: ['visible', 'enabled', 'editable', 'stable'],
    select: ['visible', 'enabled'],
    press: ['visible', 'enabled'],
    upload: ['visible', 'enabled', 'stable', 'hit'],
    drag: ['visible', 'stable', 'hit'],
    drop: ['visible', 'stable'],
  };

  // One actionability attempt (Playwright's "life of a pointer action" 2a-2e):
  // scroll into view, visible/enabled/editable, stable over two frames, then
  // the hit target. The shell retries a failed attempt until its timeout and
  // reports the last reason.
  async function actionableOnce(ref, action, clip, quiet = false) {
    const { el: control, key, s } = find(ref, quiet);
    let el = control;
    if (action === 'click' && control.matches('input[type=checkbox],input[type=radio]')) {
      if (!s.elementState(control, 'enabled').matches) return { ok: false, reason: 'disabled' };
      // A native associated label is an HTML activation target, including
      // for= labels outside the control. Custom controls commonly hide or
      // paint over the input; the original ref still identifies the value.
      const label = [...(control.labels || [])].find(label => s.elementState(label, 'visible').matches);
      if (label) el = label;
    }
    const states = STATES[action] || STATES.click;
    const shown = await intersectionRect(el);
    if (!inViewport(el, key) || shown.width < 1 || shown.height < 1) el.scrollIntoView({ block: 'center', inline: 'center', behavior: 'instant' });
    for (const state of states) {
      if (state === 'visible' && !s.elementState(el, 'visible').matches) return { ok: false, reason: 'not_visible' };
      if (state === 'enabled' && !s.elementState(el, 'enabled').matches) return { ok: false, reason: 'disabled' };
      if (state === 'editable') {
        let r;
        try { r = s.elementState(el, 'editable'); } catch { fail('bad_target', `${ref} 不是可输入的元素`); }
        if (!r.matches) return { ok: false, reason: 'readonly' };
      }
      if (state === 'stable' && !(await stable(el))) return { ok: false, reason: 'not_stable' };
    }
    const candidatesNow = async () => {
      const visible = toInstance(key, await intersectionRect(el));
      return clickCandidates(el, key, clip ? intersect(clip, visible) : visible);
    };
    let candidates = await candidatesNow();
    if (!candidates.length) {
      // Nested scrollports: bring every scrollable ancestor into this window's
      // viewport too, then re-measure (an outer scrollport may itself be off-screen).
      const ancestors = scrollableAncestors(el);
      for (const sc of ancestors) {
        sc.scrollIntoView({ block: 'center', inline: 'center', behavior: 'instant' });
        candidates = await candidatesNow();
        if (candidates.length) break;
      }
      if (!candidates.length && ancestors.length) {
        el.scrollIntoView({ block: 'center', inline: 'center', behavior: 'instant' });
        candidates = await candidatesNow();
      }
    }
    if (!candidates.length) return { ok: false, reason: 'outside_viewport', rect: box(el, key) };
    const done = (p) => ({
      ok: true, ...p, rect: box(el, key), name: cueName(s, control),
      ...(action === 'hover' ? { hidden: el.ownerDocument.hidden } : {}),
    });
    if (!states.includes('hit')) return done(candidates[0]);
    let covered = hitCheck(el, key, candidates[0].x, candidates[0].y);
    if (!covered) return done(candidates[0]);
    if (!coveringBar(covered)) return { ok: false, reason: 'covered', detail: covered.description };
    let lastCovered = covered;
    // Center covered by a sticky/fixed header or footer bar: pick another
    // uncovered point inside the target's visible part first.
    for (let i = 1; i < candidates.length; i++) {
      const p = candidates[i];
      const hit = hitCheck(el, key, p.x, p.y);
      if (!hit) return done(p);
      lastCovered = hit;
    }
    // Still covered by the bar: alternate scroll alignments (as Playwright
    // does to slide targets out from under sticky headers/footers).
    for (const block of ['end', 'start', 'nearest']) {
      el.scrollIntoView({ block, inline: 'center', behavior: 'instant' });
      await nextFrame();
      let list = await candidatesNow();
      if (!list.length) {
        const ancestors = scrollableAncestors(el);
        for (const sc of ancestors) {
          sc.scrollIntoView({ block: 'center', inline: 'center', behavior: 'instant' });
          list = await candidatesNow();
          if (list.length) break;
        }
        if (!list.length && ancestors.length) {
          el.scrollIntoView({ block, inline: 'center', behavior: 'instant' });
          list = await candidatesNow();
        }
      }
      for (const p of list) {
        const hit = hitCheck(el, key, p.x, p.y);
        if (!hit) return done(p);
        lastCovered = hit;
      }
    }
    return { ok: false, reason: 'covered', detail: lastCovered.description };
  }

  const TABLE_ROWS = 500;
  const TABLE = 'table,[role="table"],[role="grid"],[role="treegrid"]';
  const CELLS = '[role="cell"],[role="gridcell"],[role="columnheader"],[role="rowheader"]';
  function pickTable(el) {
    const inner = el.matches?.('td,th,tr,thead,tbody,tfoot,caption,[role="row"],[role="rowgroup"],' + CELLS);
    const table = el.matches?.(TABLE) ? el : inner ? el.closest(TABLE) : null;
    if (!table) return null;
    const native = table.localName === 'table';
    const rows = native ? [...table.rows] : [...table.querySelectorAll('[role="row"]')].filter((r) => r.closest(TABLE) === table);
    const shown = rows.filter((r) => r.getClientRects().length > 0);
    const cellText = (c) => String(c.innerText ?? c.textContent ?? '').replace(/[\t\r\n]+/g, ' ').replace(/\s+/g, ' ').trim();
    const line = (r) => (native ? [...r.cells] : [...r.querySelectorAll(CELLS)].filter((c) => c.closest('[role="row"]') === r)).map(cellText).join('\t');
    const header = shown.length && (native ? shown[0].parentElement?.localName === 'thead' || [...shown[0].cells].every((c) => c.localName === 'th')
      : shown[0].querySelector('[role="columnheader"]') !== null);
    const body = header ? shown.slice(1) : shown;
    const lines = (header ? [line(shown[0])] : []).concat(body.slice(0, TABLE_ROWS).map(line));
    return { tsv: lines.join('\n'), header: !!header, rows: body.length, kept: Math.min(body.length, TABLE_ROWS) };
  }

  // B-04: what the pane's top bar calls the element the Agent acts on. The
  // accessible name only (never a field's value); the shell redacts it.
  function cueName(s, el) {
    let name = '';
    try { name = s.utils.getElementAccessibleName(el, false) || ''; } catch { name = ''; }
    if (!name && el.getAttribute) name = el.getAttribute('placeholder') || '';
    return String(name).replace(/\s+/g, ' ').trim().slice(0, 80);
  }

  async function actionable(ref, action, clip, allowRelocate = false, historyArgs = {}) {
    let result, error;
    const relocatable = allowRelocate && ['click', 'hover'].includes(action);
    try { result = await actionableOnce(ref, action, clip, relocatable); } catch (e) { error = e; }
    const info = refInfo.get(parseRef(ref));
    if (relocatable && info?.locator && !info.element.deref()?.isConnected
        && (!error || error.loomCode === 'not_found')) {
      const relocated = relocate(ref);
      const next = await actionableOnce(relocated.to, action, clip);
      return { ...next, relocated, history: api.historyStep(action, { ...historyArgs, ref: relocated.to }, info.key) };
    }
    // A relocatable ref that was not relocated (no locator to try) still says what is there now.
    if (error && relocatable && error.loomCode === 'not_found' && info) throw withRecovery(error, parseRef(ref), info);
    if (error) throw error;
    return result;
  }

  // Playwright's getByRole/getByText/getByLabel/getByPlaceholder/getByTestId
  // selectors (locatorUtils): "i" is case-insensitive substring, "s" exact.
  const textSelector = (text, exact) => JSON.stringify(text) + (exact ? 's' : 'i');
  const attrSelector = (text, exact) => '"' + String(text).replace(/\\/g, '\\\\').replace(/["]/g, '\\"') + '"' + (exact ? 's' : 'i');
  function queryFor(q) {
    const exact = !!q.exact;
    const kinds = ['role', 'text', 'label', 'placeholder', 'testId'].filter(k => typeof q[k] === 'string' && q[k] !== '');
    if (kinds.length !== 1) fail('usage', 'find 需要 role、text、label、placeholder、testId 之一');
    if (q.name !== undefined && !q.role) fail('usage', 'find 的 name 只和 role 一起用');
    if (q.role) {
      if (!/^[a-z]+$/.test(q.role)) fail('usage', `不是 ARIA 角色名：${q.role}`);
      return `internal:role=${q.role}` + (typeof q.name === 'string' && q.name !== '' ? `[name=${attrSelector(q.name, exact)}]` : '');
    }
    if (q.text) return `internal:text=${textSelector(q.text, exact)}`;
    if (q.label) return `internal:label=${textSelector(q.label, exact)}`;
    if (q.placeholder) return `internal:attr=[placeholder=${attrSelector(q.placeholder, exact)}]`;
    return `internal:testid=[data-testid=${attrSelector(q.testId, true)}]`;
  }

  function describe(s, el) {
    const role = s.utils.getAriaRole(el) || el.localName;
    const name = s.utils.getElementAccessibleName(el, false);
    let line = `- ${role}${name ? ' ' + JSON.stringify(name) : ''}`;
    if (['progressbar', 'meter', 'slider', 'spinbutton'].includes(role)) {
      for (const [name, attribute] of [['value', 'aria-valuenow'], ['min', 'aria-valuemin'], ['max', 'aria-valuemax'], ['valueText', 'aria-valuetext']]) {
        const value = el.getAttribute(attribute);
        if (value !== null) line += ` [${name}=${JSON.stringify(value)}]`;
      }
    }
    const st = (state) => { try { return s.elementState(el, state).matches; } catch { return false; } };
    if (!st('enabled')) line += ' [disabled]';
    if (['checkbox', 'radio', 'switch'].includes(role) && st('checked')) line += ' [checked]';
    if (!st('visible')) line += ' [hidden]';
    return { role, name, line };
  }

  function iframeName(el) {
    return (el.getAttribute('title') || el.getAttribute('aria-label') || el.getAttribute('name') || '').trim().slice(0, 200);
  }

  // One document's snapshot lines. Each iframe line is reported in `frames`
  // (line index, what the frame is) for the Mac to fill in below it.
  function documentLines(ctx, root) {
    const key = ctx.key || '';
    const win = localWindow(key);
    if (!win) fail('frame_reloaded', '所在的 iframe 已重新加载或已移除，请重新 snapshot');
    const doc = win.document;
    if (!root && !doc.body && !doc.documentElement) return { lines: [], frames: [], refs: [] };
    const s = scriptFor(win);
    const remote = new Set(ctx.remote || []);
    let text, elements;
    try {
      text = s.ariaSnapshot(root || doc.body || doc.documentElement, { mode: 'ai', refPrefix: 'x' });
      elements = s._lastAriaSnapshot ? s._lastAriaSnapshot.elements : new Map();
    } finally {
      s._lastAriaSnapshot = undefined;
    }
    const lines = [], frames = [], refs = [], editors = new Set();
    for (const line of text.split('\n')) {
      const m = /^(\s*)- iframe (\[active\] )?\[ref=([^\]]*)\]/.exec(line);
      let out = line.replace(/\[ref=([^\]]+)\]/g, (all, internal) => {
        const el = elements.get(internal);
        if (!el) return all;
        const ref = refFor(el, ctx.prefix, key);
        const knownName = el._ariaRef && el._ariaRef.ref === internal && el.nodeName !== 'IFRAME' ? el._ariaRef.name : undefined;
        rememberLocator(ref, el, semanticScope(el, root), undefined, false, knownName);
        refs.push(ref);
        const editor = el.isContentEditable && !el.parentElement?.isContentEditable;
        if (editor) editors.add(el);
        return `[ref=${ref}]${editor ? ' [contenteditable]' : ''}`;
      });
      if (m) {
        const el = elements.get(m[3]);
        const name = el ? iframeName(el) : '';
        if (name) out = out.replace(/- iframe /, `- iframe ${JSON.stringify(name)} `);
        if (el) frames.push({ line: lines.length, indent: m[1], ...childOf(el, key, remote) });
      }
      lines.push(out);
    }
    // ariaSnapshot can collapse an empty, unnamed editing host into its
    // paragraph. Expose the actual input target without inventing an ARIA
    // role/name or assigning a ref to every inherited editable descendant.
    const scope = root || doc.body || doc.documentElement;
    for (const el of [scope, ...scope.querySelectorAll('[contenteditable]')]) {
      if (!el.isContentEditable || el.parentElement?.isContentEditable || editors.has(el) || !s.elementState(el, 'visible').matches) continue;
      const ref = refFor(el, ctx.prefix, key); refs.push(ref);
      lines.push(`- generic [ref=${ref}] [contenteditable]`);
    }
    if (!root) markSingles(refs);
    return { lines, frames, refs, url: doc.location.href };
  }

  // Indented YAML lines -> nodes with children, for viewport pruning.
  function lineTree(lines) {
    const root = { indent: -1, children: [] };
    const stack = [root];
    for (const text of lines) {
      const indent = text.length - text.trimStart().length;
      while (stack.length > 1 && stack[stack.length - 1].indent >= indent) stack.pop();
      const ref = (/\[ref=([^\]]+)\]/.exec(text) || [])[1] || null;
      const node = { indent, text, ref, children: [] };
      stack[stack.length - 1].children.push(node);
      stack.push(node);
    }
    return root;
  }

  // Elements in the viewport or within half a viewport of it.
  function nearViewport(ref) {
    const info = refInfo.get(ref);
    const el = info && info.element.deref();
    if (!el || !el.isConnected) return false;
    let b;
    try { b = box(el, info.key); } catch { return false; }
    if (!b) return false;
    const mx = innerWidth / 2, my = innerHeight / 2;
    return b.x + b.width >= -mx && b.y + b.height >= -my && b.x <= innerWidth + mx && b.y <= innerHeight + my;
  }

  function viewportLines(lines, near) {
    const out = [];
    const walk = (node, parentNear) => {
      const own = node.ref ? near(node.ref) : parentNear;
      const kept = [];
      for (const c of node.children) kept.push(...walk(c, own));
      if (own || kept.length) return [node.text, ...kept];
      return [];
    };
    for (const c of lineTree(lines).children) out.push(...walk(c, false));
    return out;
  }

  function interactiveLines(lines) {
    const out = [];
    for (const line of lines) {
      const m = /^\s*- ([a-z]+)\b.*\[ref=[^\]]+\]/.exec(line);
      if (m && (INTERACTIVE.has(m[1]) || line.includes('[cursor=pointer]') || line.includes('[contenteditable]'))) out.push(line.trim().replace(/:$/, ''));
    }
    return out;
  }

  // Myers line diff: [['=', line] | ['+', line] | ['-', line]].
  function diffLines(a, b, maxD = 4000) {
    const n = a.length, m = b.length, max = n + m, off = max + 1;
    const v = new Int32Array(2 * max + 3);
    const trace = [];
    for (let d = 0; d <= Math.min(max, maxD); d++) {
      trace.push(v.slice(off - d, off + d + 1));
      for (let k = -d; k <= d; k += 2) {
        let x = (k === -d || (k !== d && v[off + k - 1] < v[off + k + 1])) ? v[off + k + 1] : v[off + k - 1] + 1;
        let y = x - k;
        while (x < n && y < m && a[x] === b[y]) { x++; y++; }
        v[off + k] = x;
        if (x >= n && y >= m) {
          const ops = [];
          let cx = n, cy = m;
          for (let dd = d; dd > 0; dd--) {
            const pv = trace[dd];
            const kk = cx - cy;
            const prevK = (kk === -dd || (kk !== dd && pv[kk - 1 + dd] < pv[kk + 1 + dd])) ? kk + 1 : kk - 1;
            const px = pv[prevK + dd], py = px - prevK;
            while (cx > px && cy > py) { ops.push(['=', a[--cx]]); cy--; }
            if (cx === px) ops.push(['+', b[--cy]]); else ops.push(['-', a[--cx]]);
          }
          while (cx > 0) { ops.push(['=', a[--cx]]); cy--; }
          return ops.reverse();
        }
      }
    }
    return null;
  }

  // Changed lines plus the unchanged ancestor lines that place them.
  function renderDiff(ops, keep) {
    const out = [];
    let added = 0, removed = 0;
    const ancestors = []; // current unchanged path: [{indent, text, printed}]
    for (const [op, text] of ops) {
      const indent = text.length - text.trimStart().length;
      if (op === '=') {
        while (ancestors.length && ancestors[ancestors.length - 1].indent >= indent) ancestors.pop();
        ancestors.push({ indent, text, printed: false });
        continue;
      }
      if (!keep(text)) continue;
      for (const a of ancestors) {
        if (a.indent < indent && !a.printed) { out.push('  ' + a.text); a.printed = true; }
      }
      out.push((op === '+' ? '+ ' : '- ') + text);
      if (op === '+') added++; else removed++;
    }
    return { lines: out, added, removed };
  }

  // True when el (or a descendant in its tree scope) holds focus in its own
  // root and every enclosing shadow host up to el.ownerDocument is active.
  function isElementFocusedDeep(el) {
    if (!el || !el.isConnected) return false;
    let cur = el;
    let root = cur.getRootNode();
    let active = root && root.activeElement;
    if (!(active === cur || (active && cur.contains(active)))) return false;
    while (root && root.host) {
      cur = root.host;
      root = cur.getRootNode();
      active = root && root.activeElement;
      if (active !== cur) return false;
    }
    return root === el.ownerDocument;
  }

  // The element has keyboard focus within this instance's documents: its
  // document's focused element, and each local frame on the way is focused
  // in its parent. (Parents in other instances are checked by frameFocused.)
  function focusedIn(target) {
    if (!isElementFocusedDeep(target)) return false;
    let doc = target.ownerDocument;
    while (doc !== document) {
      const frame = doc.defaultView.frameElement;
      if (!frame || !isElementFocusedDeep(frame)) return false;
      doc = frame.ownerDocument;
    }
    return true;
  }

  // [element, previous inline visibility, its priority] hidden by hideFixed().
  let hidden = [];
  // Active inner scroll container bound for stitched screenshot capture (null = window).
  let captureScroller = null;

  function isDocumentScroller(el) {
    return !el || el === document.scrollingElement || el === document.documentElement;
  }

  function containsDeep(ancestor, node) {
    if (!ancestor || !node) return false;
    for (let cur = node; cur; cur = cur.parentNode || cur.host || null) {
      if (cur === ancestor) return true;
    }
    return false;
  }

  function scrollportRect(el) {
    const r = el.getBoundingClientRect();
    return intersect({
      x: r.left + el.clientLeft,
      y: r.top + el.clientTop,
      width: el.clientWidth,
      height: el.clientHeight,
    }, viewRect(window));
  }

  function ensureScrollerInView(el) {
    const r = el.getBoundingClientRect();
    if (r.top < 0 || r.left < 0 || r.bottom > window.innerHeight || r.right > window.innerWidth) {
      el.scrollIntoView({ block: 'nearest', inline: 'nearest', behavior: 'instant' });
    }
  }

  function enclosingScrollerOf(el) {
    const doc = el.ownerDocument;
    const win = doc.defaultView;
    for (let e = el.parentElement || (el.getRootNode() && el.getRootNode().host);
         e && e.nodeType === 1 && !isDocumentScroller(e);
         e = e.parentElement || (e.getRootNode() && e.getRootNode().host)) {
      const cs = win.getComputedStyle(e);
      const y = /(auto|scroll|overlay)/.test(cs.overflowY) && e.scrollHeight > e.clientHeight + 2;
      const x = /(auto|scroll|overlay)/.test(cs.overflowX) && e.scrollWidth > e.clientWidth + 2;
      if (x || y) return e;
    }
    return doc.scrollingElement || doc.documentElement;
  }

  function detectPrimaryScroller() {
    const minW = window.innerWidth * 0.35;
    const minH = window.innerHeight * 0.35;
    const root = document.body || document.documentElement;
    if (!root) return null;
    const candidates = [];
    for (const el of [root, ...root.querySelectorAll('*')]) {
      if (isDocumentScroller(el)) continue;
      const tag = el.localName;
      if (tag === 'select' || tag === 'textarea' || tag === 'input') continue;
      const cs = getComputedStyle(el);
      if (cs.display === 'none' || cs.visibility === 'hidden' || parseFloat(cs.opacity) === 0) continue;
      const scrollsY = /(auto|scroll|overlay)/.test(cs.overflowY) && el.scrollHeight > el.clientHeight + 20;
      const scrollsX = /(auto|scroll|overlay)/.test(cs.overflowX) && el.scrollWidth > el.clientWidth + 20;
      if (!scrollsY && !scrollsX) continue;
      const clip = scrollportRect(el);
      if (clip.width < minW || clip.height < minH) continue;
      const isMain = tag === 'main' || el.getAttribute('role') === 'main' || !!el.closest('main, [role="main"]');
      const area = clip.width * clip.height;
      const overflow = Math.max(0, el.scrollHeight - el.clientHeight) * Math.max(1, el.clientWidth)
        + Math.max(0, el.scrollWidth - el.clientWidth) * Math.max(1, el.clientHeight);
      candidates.push({ el, isMain, area, overflow });
    }
    if (!candidates.length) return null;
    candidates.sort((a, b) =>
      (Number(b.isMain) - Number(a.isMain))
      || (b.area - a.area)
      || (b.overflow - a.overflow)
    );
    return candidates[0].el;
  }

  function isCanvasNonEmpty(canvas) {
    if (!(canvas.width > 0 && canvas.height > 0)) return false;
    const pw = Math.min(canvas.width, 64);
    const ph = Math.min(canvas.height, 64);
    const scratch = document.createElement('canvas');
    scratch.width = pw;
    scratch.height = ph;
    let ctx;
    try { ctx = scratch.getContext('2d', { willReadFrequently: true }); } catch { return true; }
    if (!ctx) return true;
    try {
      ctx.imageSmoothingQuality = 'high';
      ctx.drawImage(canvas, 0, 0, pw, ph);
      const data = ctx.getImageData(0, 0, pw, ph).data;
      for (let i = 3; i < data.length; i += 4) {
        if (data[i] !== 0) return true;
      }
      return false;
    } catch {
      // SecurityError means cross-origin media was drawn onto the canvas -> non-empty.
      return true;
    }
  }

  function pageBox(el, key, what) {
    el.scrollIntoView({ block: 'center', inline: 'center', behavior: 'instant' });
    const r = el.getBoundingClientRect();
    if (!(r.width > 0 && r.height > 0)) fail('not_visible', `${what} 不可见（尺寸为 0 或未渲染）`);
    const b = toInstance(key, { x: r.left, y: r.top, width: r.width, height: r.height });
    return {
      x: b.x + window.scrollX,
      y: b.y + window.scrollY,
      width: b.width,
      height: b.height,
      scrollX: window.scrollX,
      scrollY: window.scrollY,
      devicePixelRatio: window.devicePixelRatio,
    };
  }

  function valueOf(el) {
    if (el.isContentEditable) return el.innerText.replace(/\n$/, '');
    return 'value' in el ? String(el.value) : el.textContent;
  }

  // The element under a point of this instance's viewport, through open
  // shadow roots and local frames. A remote iframe stops the walk: the Mac
  // continues in that frame's own instance.
  function pickTarget(x, y, remote) {
    let doc = document, key = '', px = x, py = y, outer = null;
    for (let depth = 0; depth < 10; depth++) {
      let el = doc.elementFromPoint(px, py);
      while (el && el.shadowRoot) {
        const inner = el.shadowRoot.elementFromPoint(px, py);
        if (!inner || inner === el) break;
        el = inner;
      }
      if (!el) return null;
      if (el.localName !== 'iframe' && el.localName !== 'frame') return { el, key, outer };
      const child = childOf(el, key, remote);
      if (child.kind !== 'local') {
        if (child.kind === 'remote') {
          const m = frameMap(el, 0, 0);
          return { el, key, outer, remote: { path: child.path, content: outer ? mapRect(outer, m.content) : m.content } };
        }
        return { el, key, outer }; // blocked or empty: the iframe itself
      }
      const win = el.contentWindow;
      let m = frameMap(el, win.innerWidth, win.innerHeight);
      px = (px - m.content.x) / m.kx; py = (py - m.content.y) / m.ky;
      if (outer) m = { content: mapRect(outer, m.content), kx: m.kx * outer.kx, ky: m.ky * outer.ky };
      outer = m;
      key = child.key;
      doc = win.document;
    }
    return null;
  }

  function pickLabel(el) {
    const id = el.id ? '#' + el.id : '';
    const cls = !id && el.classList.length ? '.' + [...el.classList].slice(0, 2).join('.') : '';
    const r = el.getBoundingClientRect();
    return `${el.localName}${id}${cls} ${Math.round(r.width)}×${Math.round(r.height)}`.slice(0, 120);
  }

  function pickRect(hit) {
    const r = hit.el.getBoundingClientRect();
    const b = { x: r.left, y: r.top, width: r.width, height: r.height };
    return hit.outer ? mapRect(hit.outer, b) : b;
  }

  // Ancestor facts for the stable selector (BrowserDesignSelector.format in
  // LoomKit decides): unique id/data-testid and same-tag sibling position,
  // up to the element's document or shadow root.
  function selectorSteps(el) {
    const root = el.getRootNode();
    const unique = (sel) => { try { return root.querySelectorAll(sel).length === 1; } catch { return false; } };
    const steps = [];
    for (let e = el; e && e.nodeType === 1 && steps.length < 40; e = e.parentElement) {
      const tag = e.localName, id = e.id || null, testId = e.getAttribute('data-testid');
      let index = 1, count = 1;
      if (e.parentElement) {
        const same = [...e.parentElement.children].filter((c) => c.localName === tag);
        count = same.length; index = same.indexOf(e) + 1;
      }
      steps.unshift({
        tag, id, testId, classes: [...e.classList].slice(0, 4), index, count,
        idUnique: !!id && unique('#' + CSS.escape(id)),
        testIdUnique: !!testId && unique(`[data-testid="${CSS.escape(testId)}"]`),
      });
    }
    return steps;
  }

  const PICK_STYLES = ['display', 'position', 'box-sizing', 'width', 'height', 'margin', 'padding', 'color', 'background-color',
    'font-family', 'font-size', 'font-weight', 'line-height', 'text-align', 'border', 'border-radius', 'box-shadow', 'opacity',
    'z-index', 'gap', 'flex-direction', 'justify-content', 'align-items', 'grid-template-columns', 'overflow'];
  const PICK_DEFAULTS = new Set(['', 'none', 'normal', 'auto', '0px', 'visible', 'start', 'row', 'stretch', '1', 'rgba(0, 0, 0, 0)']);

  // The nearest element that scrolls (itself or an ancestor), else the
  // document's scrolling element.
  function scrollerOf(el) {
    const win = el.ownerDocument.defaultView;
    for (let e = el; e && e.nodeType === 1; e = e.parentElement || (e.getRootNode() && e.getRootNode().host)) {
      const cs = win.getComputedStyle(e);
      const y = /(auto|scroll|overlay)/.test(cs.overflowY) && e.scrollHeight > e.clientHeight;
      const x = /(auto|scroll|overlay)/.test(cs.overflowX) && e.scrollWidth > e.clientWidth;
      if (x || y) return e;
    }
    return el.ownerDocument.scrollingElement || el.ownerDocument.documentElement;
  }

  // ---- Drag (v1.42) ----

  // The nearest draggable="true" element (through shadow hosts): HTML5 DnD.
  function draggableOf(el) {
    for (let e = el; e && e.nodeType === 1; e = e.parentElement || (e.getRootNode() && e.getRootNode().host)) {
      if (e.getAttribute('draggable') === 'true') return e;
    }
    return null;
  }

  // While the shell drags with native mouse events, a trusted dragstart
  // (a page that turns draggable on at mousedown, like SortableJS) would
  // start the system drag session, which follows the real cursor. The guard
  // cancels it and the shell finishes with html5Drag instead.
  let guard = null;

  function stopGuard() {
    const g = guard;
    guard = null;
    if (g) g.win.removeEventListener('dragstart', g.listener, true);
    return { tripped: !!(g && g.tripped) };
  }

  const lerp = (a, b, t) => ({ x: a.x + (b.x - a.x) * t, y: a.y + (b.y - a.y) * t });

  // Background WebKit views may discard native mouse moves. Track the last
  // synthetic target weakly so another move inside it doesn't repeat entry.
  let lastHover;

  function hoverBranch(node, other) {
    const branch = [];
    for (let n = node; n && !containsDeep(n, other); n = n.parentElement || n.getRootNode().host) branch.push(n);
    return branch;
  }

  function dispatchHover(target, x, y) {
    const doc = target.ownerDocument, win = doc.defaultView;
    const old = lastHover?.deref();
    const prev = old?.isConnected && old.ownerDocument === doc ? old : null;
    function fire(node, type, relatedTarget = null) {
      const bubbles = !/(enter|leave)$/.test(type);
      const init = { bubbles, cancelable: bubbles, composed: bubbles, view: win, clientX: x, clientY: y, relatedTarget };
      const event = type.startsWith('pointer')
        ? new win.PointerEvent(type, { ...init, pointerId: 1, pointerType: 'mouse', isPrimary: true, button: -1 })
        : new win.MouseEvent(type, init);
      node.dispatchEvent(event);
    }
    if (prev !== target) {
      if (prev) {
        const leaving = hoverBranch(prev, target);
        fire(prev, 'pointerout', target);
        for (const el of leaving) fire(el, 'pointerleave', target);
        fire(prev, 'mouseout', target);
        for (const el of leaving) fire(el, 'mouseleave', target);
        // A leave handler may have moved or replaced the next trigger.
        if (!target.isConnected || hitElementAt(doc, x, y) !== target) fail('not_found', '悬停目标已变化，请重新 snapshot');
      }
      lastHover = new WeakRef(target);
      const entering = hoverBranch(target, prev).reverse();
      fire(target, 'pointerover', prev);
      for (const el of entering) fire(el, 'pointerenter', prev);
      fire(target, 'mouseover', prev);
      for (const el of entering) fire(el, 'mouseenter', prev);
    }
    fire(target, 'pointermove');
    fire(target, 'mousemove');
  }

  const api = {
    configure(opts) { if (opts && opts.browserName) browserName = opts.browserName; },

    // drag: guard the source's document; html5 when the source is (inside)
    // a draggable="true" element.
    dragStart(ref) {
      const { el } = find(ref);
      stopGuard();
      const g = { win: el.ownerDocument.defaultView, tripped: false };
      g.listener = (e) => {
        if (!e.isTrusted) return;
        g.tripped = true;
        e.preventDefault();
        e.stopImmediatePropagation();
      };
      g.win.addEventListener('dragstart', g.listener, true);
      guard = g;
      return { html5: !!draggableOf(el) };
    },
    dragTripped() { return !!(guard && guard.tripped); },
    dragStop() { return stopGuard(); },

    // HTML5 drag and drop with script events (isTrusted false: WebKit has no
    // public API for a trusted DnD session at a given point): dragstart on
    // the draggable source, drag/dragenter/dragover/dragleave along the line
    // from `from` to `to` (this instance's viewport) on the element under
    // each point, drop where the last dragover was accepted, dragend. One
    // DataTransfer carries the page's setData to getData; a constructed
    // DataTransfer keeps dropEffect/effectAllowed at "none" (browsers allow
    // setting them only on a real drag), so a page that reads dropEffect in
    // dragend sees "none". The drop target must be in this instance's
    // documents.
    async html5Drag(ref, from, to, opts = {}) {
      const { el } = find(ref);
      const src = draggableOf(el) || el;
      const remote = new Set(opts.remote || []);
      const steps = Math.max(2, Math.min(40, Math.floor(opts.steps || 10)));
      const dt = new (src.ownerDocument.defaultView.DataTransfer)();
      // element under an instance point and the point in its own document
      const at = (p) => {
        const hit = pickTarget(p.x, p.y, remote);
        if (!hit) return null;
        if (hit.remote) fail('unsupported', 'HTML5 拖放的目标在另一个跨源 frame 里，脚本事件无法跨 frame 传递 DataTransfer');
        const local = hit.outer ? { x: (p.x - hit.outer.content.x) / hit.outer.kx, y: (p.y - hit.outer.content.y) / hit.outer.ky } : p;
        return { el: hit.el, x: local.x, y: local.y };
      };
      const fire = (target, type, p) => {
        const win = target.ownerDocument.defaultView;
        const cancelable = !['dragleave', 'dragend'].includes(type);
        const ev = new win.DragEvent(type, { bubbles: true, cancelable, composed: true, view: win, detail: 0,
          clientX: p.x, clientY: p.y, screenX: p.x, screenY: p.y, button: 0, buttons: type === 'dragend' || type === 'drop' ? 0 : 1, dataTransfer: dt });
        return !target.dispatchEvent(ev); // true: the page called preventDefault
      };
      const start = at(from) || { el: src, ...from };
      if (fire(src, 'dragstart', start)) return { method: 'html5-synthetic', started: false, dropped: false, note: '页面取消了 dragstart，没有开始拖动' };
      let current = null, accepted = false, last = start;
      for (let i = 1; i <= steps; i++) {
        const h = at(lerp(from, to, i / steps));
        fire(src, 'drag', last);
        if (h && h.el !== current) {
          if (current && current.isConnected) fire(current, 'dragleave', last);
          fire(h.el, 'dragenter', h);
          current = h.el;
        }
        if (h) {
          last = h;
          accepted = fire(current, 'dragover', h);
        } else accepted = false;
        await nextFrame();
      }
      let dropped = false;
      if (current && accepted) dropped = fire(current, 'drop', last);
      else if (current && current.isConnected) fire(current, 'dragleave', last);
      fire(src, 'dragend', last);
      const target = current ? describe(scriptFor(current.ownerDocument.defaultView), current).line : null;
      return { method: 'html5-synthetic', started: true, accepted, dropped, target,
        note: '页面收到的是脚本合成的 HTML5 拖放事件（isTrusted 为 false，dataTransfer.dropEffect 恒为 none）' };
    },

    // The frame instance owns x,y. Descend into local frames for client
    // coordinates and send events to the actual descendant under the pointer.
    syntheticHover(ref, x, y) {
      const { el, key } = find(ref);
      const { outer } = localMaps(key);
      const px = outer ? (x - outer.content.x) / positiveScale(outer.kx) : x;
      const py = outer ? (y - outer.content.y) / positiveScale(outer.ky) : y;
      const target = hitElementAt(el.ownerDocument, px, py);
      if (!containsDeep(el, target) || hitCheck(el, key, x, y)) {
        fail('not_found', `@${ref} 的悬停位置已变化或被遮挡，请重新 snapshot`);
      }
      dispatchHover(target, px, py);
      return {};
    },

    // One document's lines: ctx {key: local frame ("" own document),
    // prefix: the Mac's name for it, remote: paths of frames with their own
    // instance}; opts {root, viewport}. `near` lists the refs near this
    // instance's viewport when opts.viewport.
    frameLines(ctx = {}, opts = {}) {
      let root = null;
      if (opts.root) {
        const f = find(opts.root);
        if (f.key !== (ctx.key || '')) fail('usage', `${opts.root} 不在这个 frame 里`);
        root = f.el;
      }
      const out = documentLines(ctx, root);
      if (opts.viewport) out.near = out.refs.filter(nearViewport);
      delete out.refs;
      return out;
    },

    // The whole (composed) snapshot: diff against the last one of the same
    // root, viewport pruning (near: refs to keep), interactive filter, max.
    // Every call stores the full lines as the next --diff baseline.
    snapshotFinish(full, near, opts = {}, rootKey = '') {
      lastSnapshotRefs = full.map(l => (/\[ref=([^\]]+)\]/.exec(l) || [])[1]).filter(Boolean);
      const keepNear = new Set(near || []);
      const isNear = (ref) => keepNear.has(ref);
      const prev = lastSnapshot.get(rootKey);
      const wasInteractive = lastInteractive.get(rootKey) === true;
      setCapped(lastSnapshot, rootKey, full);
      const keepLine = (line) => {
        if (opts.interactive && !interactiveLines([line]).length) return false;
        if (opts.viewport) {
          const ref = (/\[ref=([^\]]+)\]/.exec(line) || [])[1];
          if (ref && !isNear(ref)) return false;
        }
        return true;
      };
      let lines, header = null, diff = false, interactive = !!opts.interactive;
      if (opts.diff && prev) {
        const ops = diffLines(prev, full);
        const d = ops && renderDiff(ops, keepLine);
        // A page that was mostly replaced (another route, another tab): the
        // diff lists the old page's lines as removed and all the new text as
        // added, more than reading the new page the way the Agent read the
        // last one. Then it gets that read instead of a diff.
        const reread = d && (() => {
          let l = full;
          if (opts.viewport) l = viewportLines(l.slice(), isNear);
          return interactive || wasInteractive ? interactiveLines(l) : l;
        })();
        if (d && d.lines.join('\n').length < reread.join('\n').length) {
          diff = true;
          header = d.added || d.removed ? `[与上次快照相比：+${d.added} -${d.removed} 行]` : '[与上次快照相比没有变化]';
          lines = d.lines;
        } else if (wasInteractive && !interactive) {
          interactive = true;
          header = '[变化太多，返回完整快照；上次是 -i，这次同样只列可交互元素，要整页文字用 snapshot]';
        } else {
          header = '[变化太多，返回完整快照]';
        }
      } else if (opts.diff) {
        header = '[没有可比较的上次快照（新页面或首次快照），返回完整快照]';
      }
      if (!diff) {
        lines = full.slice();
        if (opts.viewport) lines = viewportLines(lines, isNear);
        if (interactive) lines = interactiveLines(lines);
        setCapped(lastInteractive, rootKey, interactive);
      }
      const total = lines.length;
      // A snapshot taken again after an action is mostly lines the Agent has
      // already read (refs stay with their elements): say how many, so an
      // Agent that re-takes the list after every click finds out about --diff.
      let same = 0;
      if (!opts.diff && prev && total >= REPEAT_MIN_LINES) {
        const before = new Set(prev.map(l => l.trim().replace(/:$/, '')));
        for (const l of lines) if (before.has(l.trim().replace(/:$/, ''))) same++;
      }
      const max = opts.max > 0 ? Math.floor(opts.max) : 0;
      if (max && lines.length > max) {
        lines = lines.slice(0, max);
        lines.push(`[已截断：还有 ${total - max} 行；用 --root @eN、--viewport 或 find 缩小范围]`);
      } else if (opts.viewport && !diff && total < full.length) {
        lines.push(`[--viewport：省略视口外 ${full.length - total} 行]`);
      }
      if (same / total >= REPEAT_SAME_RATIO) lines.push(`[与上次快照相同的行占 ${Math.round(same * 100 / total)}%（共 ${total} 行）；操作后只想看变化，用 --diff]`);
      if (header) lines.unshift(header);
      return { text: lines.join('\n'), lines: total, total: full.length, diff };
    },

    // The local frames under a document of this instance, depth first:
    // [{key, parent, url}]. The Mac names them and searches each (find,
    // text, wait --text).
    localFrames(ctx = {}) {
      const remote = new Set(ctx.remote || []);
      const out = [];
      const visit = (key) => {
        const win = localWindow(key);
        if (!win) return;
        for (const el of queryFramesDeep(win.document)) {
          const child = childOf(el, key, remote);
          if (child.kind === 'local') { out.push({ key: child.key, parent: key, url: child.url }); visit(child.key); }
        }
      };
      visit(ctx.key || '');
      return out;
    },

    // v1.48: semantic facts only; CSS is formatted by BrowserDesignSelector,
    // the same formatter used by the user's element picker.
    demoTarget(el) {
      if (!el || el.nodeType !== 1) return null;
      const s = scriptFor(el.ownerDocument.defaultView);
      const d = describe(s, el);
      const path = pathOf(el.ownerDocument.defaultView);
      if (path === null) fail('frame_reloaded', '录制元素所在的 frame 已移除');
      return { role: s.utils.getAriaRole(el) || '', name: d.name, testId: el.getAttribute('data-testid') || '',
        selectorPath: selectorSteps(el), framePath: path ? path.split('.').map(Number) : [], frameURL: el.ownerDocument.location.href };
    },

    // v1.49: semantic history facts captured before an Agent write. Only
    // explicitly allowed arguments leave this world; script bodies never do.
    historyFocus(key = '') {
      let el=localWindow(key)?.document.activeElement;
      while (el?.shadowRoot?.activeElement) el=el.shadowRoot.activeElement;
      return {child: el && ['IFRAME','FRAME'].includes(el.tagName) ? pathOf(el.contentWindow) : null};
    },
    // Commit before input dispatch, not during geometry checks. Keep this
    // state on issued refs even if the event synchronously removes the node.
    // Aborted/partially delivered input never reopens automatic relocation.
    commitWrite(args = {}, ctx = {}) {
      let el, key = ctx.key || '';
      if (args.ref) { const found = find(args.ref); el = found.el; key = found.key; }
      else if (args.focused) {
        el = localWindow(key)?.document.activeElement;
        while (el?.shadowRoot?.activeElement) el = el.shadowRoot.activeElement;
      } else if (Number.isFinite(args.x) && Number.isFinite(args.y)) {
        const hit = pickTarget(args.x, args.y, new Set(ctx.remote || []));
        if (hit?.remote) fail('frame_reloaded', '写操作目标在另一个 frame，请重新 snapshot');
        el = hit?.el; key = hit?.key || key;
      }
      if (!el) return {};
      const ref = args.ref ? parseRef(args.ref) : refFor(el, ctx.prefix || '', key);
      refInfo.get(ref).used = true;
      if (args.from) { const original = refInfo.get(parseRef(args.from)); if (original) original.used = true; }
      // Coordinate input affects the hit element and any issued containing
      // control, without reading values or creating refs for its ancestors.
      if (!args.ref && !args.focused) for (let p = el.parentElement; p; p = p.parentElement) {
        const info = refInfo.get(refByElement.get(p)); if (info) info.used = true;
      }
      return { ref };
    },
    historyStep(op, args = {}, key = '') {
      let el;
      if (args.ref) el = find(args.ref).el;
      else if (Number.isFinite(args.x) && Number.isFinite(args.y)) el = pickTarget(args.x, args.y, [])?.el;
      else { el = localWindow(key)?.document.activeElement; while (el?.shadowRoot?.activeElement) el=el.shadowRoot.activeElement; }
      const target = el ? this.demoTarget(el) : null;
      const secret = el && globalThis.__loomDemo.secret(el);
      const step = {action:op, ...(target ? {target} : {})};
      if (op === 'fill' || op === 'type') {
        step.action='fill';
        if(secret) {step.secret=secret;step.text=`{{${secret}}}`;}
        else step.text=op==='type' ? String(valueOf(el) || '') + String(args.text || '') : args.text;
      } else if(op==='select') {
        if(secret) {step.secret=secret;step.values=[`{{${secret}}}`];}
        else step.values=args.values || [args.value];
      } else if(op==='click') {
        step.action=args.button==='right'?'contextmenu':args.clickCount===2?'dblclick':'click';
        if(el && ['checkbox','radio','switch'].includes(scriptFor(el.ownerDocument.defaultView).utils.getAriaRole(el))) {
          step.action='check';step.checked=el.checked === undefined ? el.getAttribute('aria-checked')!=='true' : !el.checked;
        }
      } else if(op==='press') step.key=secret && /^[a-z0-9]$/i.test(args.key) ? '{{key}}' : args.key;
      else if(op==='drag') {if(args.by)step.by=args.by;if(args.offset)step.offset=args.offset;}
      else if(op==='upload') step.files=(args.files || []).map(f=>f.name);
      else {
        step.action='command';step.op=op;step.args={};
        if(op==='scroll') {step.args.dx=args.dx;step.args.dy=args.dy;}
        if(op==='eval') {step.args.script='{{script}}';delete step.target;}
        if(op==='dialog') {step.args.action=args.action;if(args.text!==undefined)step.args.text='{{dialog_text}}';delete step.target;}
      }
      if(target)step.ref=args.ref || refFor(el,'',key);
      return step;
    },

    demoRecord(id, key = '') {
      const win = localWindow(key);
      if (!win) fail('frame_reloaded', '录制的 frame 已离开');
      globalThis.__loomDemo.start(id, win.document);
      return true;
    },

    demoFramePath(key = '') {
      const w = localWindow(key);
      return w ? pathOf(w) : null;
    },
    demoFrameURL(key = '') { return localWindow(key)?.location.href || ''; },

    // Exact semantic identity. A CSS fallback must still have the recorded
    // role/name, so a renamed/replaced button cannot silently do another job.
    locate(target, ctx = {}) {
      const key = ctx.key || '', win = localWindow(key);
      if (!win) fail('frame_reloaded', '演示所在的 frame 已移除');
      const s = scriptFor(win), attempts = [];
      const choices = [];
      if (target.testId) choices.push(['testid', queryFor({ testId: target.testId, exact: true })]);
      if (target.role) choices.push(['role+名称', queryFor({ role: target.role, name: target.name, exact: true })]);
      if (target.css) choices.push(['CSS', target.css]);
      for (const [via, selector] of choices) {
        let found;
        try { found = s.querySelectorAll(s.parseSelector(selector), win.document); }
        catch (e) { fail('usage', `演示的 ${via} 无效：${e.message}`); }
        found = found.filter(el => s.elementState(el, 'visible').matches);
        if (via === 'role+名称' || via === 'CSS') found = found.filter(el => {
          const d = describe(s, el);
          return (!target.role || d.role === target.role) && (target.name === undefined || d.name === target.name);
        });
        attempts.push(`${via} ${JSON.stringify(selector)}：${found.length} 个匹配`);
        if (found.length > 1) continue;
        if (found.length === 1) {
          const el = found[0], ref = refFor(el, ctx.prefix, key);
          rememberLocator(ref, el, null, target, true);
          const checked = ['checkbox', 'radio', 'switch'].includes(describe(s, el).role) ? s.elementState(el, 'checked').matches : undefined;
          return { ref, via, attempts, checked };
        }
      }
      fail('not_found', `找不到演示目标（定位用了 ${attempts.join('；') || '无可用定位'}）`);
    },

    // Playwright getBy* semantics over one document (ctx.key). Matches keep
    // their refs for click/fill.
    async find(q, ctx = {}) {
      const selector = queryFor(q || {});
      const limit = Math.max(1, Math.min(200, Math.floor(q.limit || 20)));
      let root, key = ctx.key || '', s;
      if (q.root) {
        const f = find(q.root);
        if (f.key !== key) return { matches: [], total: 0, selector };
        root = f.el; s = f.s;
      } else {
        const win = localWindow(key);
        if (!win) fail('frame_reloaded', '所在的 iframe 已重新加载或已移除，请重新 snapshot');
        root = win.document; s = scriptFor(win);
      }
      const matches = [];
      let total = 0;
      let found;
      try { found = s.querySelectorAll(s.parseSelector(selector), root); } catch (e) { fail('usage', `find 查询无效：${e && e.message || e}`); }
      for (const el of found) {
        if (q.scroll) {
          if (!s.elementState(el, 'visible').matches) continue;
          const shown = await intersectionRect(el);
          if (shown.width < 1 || shown.height < 1) continue;
        }
        total++;
        if (matches.length >= limit) continue;
        const d = describe(s, el);
        const ref = refFor(el, ctx.prefix, key);
        rememberLocator(ref, el, q.root || semanticScope(el, null), q, true);
        matches.push({ ref, role: d.role, name: d.name, line: `${d.line} [ref=${ref}]` });
      }
      // A role query over the whole document that found one control: its
      // role+name has no twin.
      if (q.role && !q.root && !q.scroll && total === 1) for (const m of matches) markSingle(m.ref, true);
      return { matches, total, selector };
    },

    // A bounded scroll search is orchestrated by the native shell, one
    // scroll per content-world call, so its permission gate is checked
    // between every mutation. No class names or component-specific DOM.
    findScrollers(q, ctx = {}) {
      const key = ctx.key || '', win = localWindow(key);
      if (!win) fail('frame_reloaded', '所在的 iframe 已移除，请重新 snapshot');
      const root = q.root ? find(q.root).el : win.document;
      const s = scriptFor(win), scrolling = win.document.scrollingElement;
      const list = [root, ...root.querySelectorAll('*')].filter(el => {
        if (el.nodeType !== 1 || el.clientHeight < 1 || el.scrollHeight <= el.clientHeight + 1) return false;
        if (!s.elementState(el, 'visible').matches) return false;
        return el === scrolling || /auto|scroll|hidden/.test(win.getComputedStyle(el).overflowY);
      });
      // Actual list/grid scrollports precede the document and outer wrappers.
      list.sort((a, b) => Number(b !== scrolling) - Number(a !== scrolling) || Number(/^(listbox|tree|grid)$/.test(s.utils.getAriaRole(b))) - Number(/^(listbox|tree|grid)$/.test(s.utils.getAriaRole(a))));
      return { containers: list.slice(0, 8).map(el => ({ ref: refFor(el, ctx.prefix, key), label: describe(s, el).line, y: el.scrollTop })), truncated: list.length > 8 };
    },

    async findScrollStep(ref, reset = false) {
      const { el } = find(ref);
      const before = el.scrollTop;
      el.scrollTo({ top: reset ? 0 : before + Math.max(1, Math.floor(el.clientHeight * 0.8)), behavior: 'instant' });
      await nextFrame(); await nextFrame();
      return { y: el.scrollTop, end: Math.max(0, el.scrollHeight - el.clientHeight), moved: el.scrollTop !== before };
    },

    // Capture only an action's page notices, in this isolated content world.
    // A text-only fallback reports visible structure when a component omits
    // ARIA; it never guesses whether that text means success or failure.
    feedbackStart(key = '') {
      const win = localWindow(key);
      if (!win) fail('frame_reloaded', '所在的 iframe 已变化');
      const doc = win.document, s = scriptFor(win), messages = new Map();
      const excluded = 'input,textarea,select,[contenteditable],script,style';
      const noticeText = target => {
        // A live region can wrap a form or editor. Reading its textContent
        // would bypass the leaf-level exclusion and expose input contents.
        const parts = [], walk = doc.createTreeWalker(target, 4);
        while (walk.nextNode()) {
          if (!walk.currentNode.parentElement?.closest(excluded)) parts.push(walk.currentNode.textContent);
        }
        return parts.join('');
      };
      const record = node => {
        if (messages.size >= 20) return;
        let el = node.nodeType === 1 ? node : node.parentElement;
        if (!el || el.closest(excluded)) return;
        const live = el.closest('[role=alert],[role=status],[role=log],[aria-live]:not([aria-live=off])');
        const target = live || el;
        if (!live && !s.elementState(target, 'visible').matches) return;
        if (live && target.isConnected && !s.elementState(target, 'visible').matches) return;
        const text = (live ? noticeText(target) : node.nodeType === 3 ? node.textContent : noticeText(target)).replace(/\s+/g, ' ').trim().slice(0, 300);
        if (!text || messages.size >= 20) return;
        const role = live ? live.getAttribute('role') || 'live' : 'text';
        messages.set(role + '\n' + text, { role, text });
      };
      const scan = node => {
        if (messages.size >= 20) return;
        if (node.nodeType === 3) { record(node); return; }
        if (node.nodeType !== 1) return;
        if (node.matches('[role=alert],[role=status],[role=log],[aria-live]:not([aria-live=off])')) record(node);
        if (messages.size >= 20) return;
        const walk = doc.createTreeWalker(node, 4);
        while (messages.size < 20 && walk.nextNode()) record(walk.currentNode);
      };
      const receive = records => {
        if (messages.size >= 20) return;
        for (const r of records) {
          if (messages.size >= 20) return;
          if (r.type === 'characterData') record(r.target);
          else {
            for (const node of r.addedNodes) {
              if (messages.size >= 20) return;
              scan(node);
            }
            if (messages.size >= 20) return;
            if (r.target.nodeType === 1 && r.target.closest('[role=alert],[role=status],[role=log],[aria-live]:not([aria-live=off])')) record(r.target);
          }
        }
      };
      const observer = new win.MutationObserver(receive);
      observer.observe(doc.documentElement, { subtree: true, childList: true, characterData: true });
      const token = String(++feedbackSeq);
      feedbackRecords.set(token, { observer, receive, messages, key, base: effectBaseline(win) });
      return token;
    },
    // What the action changed in this document, compared with feedbackStart:
    // dialogs that opened or closed (with the refs of their fields and
    // buttons), options that appeared (a dropdown), and validation errors.
    // Call before feedbackFinish, which drops the record. skipRef: the
    // control a `fill` wrote to; the fill's own reply already states its value.
    effectsFinish(token, prefix = '', skipRef = '') {
      const rec = feedbackRecords.get(token);
      const win = rec && localWindow(rec.key);
      if (!win) return {};
      const doc = win.document, s = scriptFor(win), b = rec.base, key = rec.key, out = {};
      const opened = visibleAll(doc, POPUP_ROLES, s).filter(el => !b.dialogs.has(el));
      const closed = [...b.dialogs].filter(el => !visibleNow(s, el));
      if (opened.length || closed.length) {
        out.dialogs = {};
        if (opened.length) out.dialogs.opened = opened.slice(0, 3).map(el => dialogInfo(s, el, doc, prefix, key));
        if (closed.length) out.dialogs.closed = closed.slice(0, 3).map(el => {
          const role = el.localName === 'dialog' ? 'dialog' : el.getAttribute('role') || 'dialog';
          return { role, name: accName(s, el, 80) || shortText(el.querySelector('h1,h2,h3,h4,h5,h6,[role=heading]')?.textContent, 80) };
        });
      }
      const items = visibleAll(doc, ITEM_ROLES, s).filter(el => !b.items.has(el));
      if (items.length) {
        out.options = { total: items.length, items: items.slice(0, 12).map(el => {
          const c = candidateOf(s, el, prefix, key);
          if (el.getAttribute('aria-selected') === 'true' || el.getAttribute('aria-checked') === 'true') c.selected = true;
          return c;
        }) };
      }
      // Controls that were there before and now hold another value or state:
      // the field that was filled or toggled, the combobox that now shows the
      // option just picked, a dropdown that opened (aria-expanded).
      const changed = [];
      for (const el of Array.from(doc.querySelectorAll(CHANGE_SELECTOR)).slice(0, EFFECT_SCAN)) {
        const was = b.fields.get(el);
        if (was === undefined || was === fieldSignature(el) || !visibleNow(s, el)) continue;
        const ref = refFor(el, prefix, key);
        if (ref === skipRef) continue;
        rememberLocator(ref, el, semanticScope(el, null));
        markUnique(s, el, ref);
        changed.push({ ref, ...stateInfo(s, el) });
        if (changed.length >= 6) break;
      }
      if (changed.length) out.changed = changed;
      const errors = [], errorEls = [];
      for (const el of visibleAll(doc, '[aria-invalid=true]', s).filter(el => !b.invalid.has(el)).slice(0, 5)) {
        errors.push({ ...candidateOf(s, el, prefix, key, true), message: fieldMessage(el, doc) });
        errorEls.push(el);
      }
      const active = activeInvalid(doc);
      if (active && active !== b.activeInvalid && errors.length < 5 && !errors.some(e => refByElement.get(active) === e.ref)) {
        errors.push({ ...candidateOf(s, active, prefix, key, true), message: shortText(active.validationMessage, 120) });
        errorEls.push(active);
      }
      if (errors.length) {
        out.errors = errors;
        // After a failed submit the Agent needs the form's buttons again, and
        // a page that re-rendered the form has new ones.
        const scope = errorEls[0].closest(POPUP_ROLES) || errorEls[0].closest('form');
        const buttons = scope ? collectButtons(s, scope, prefix, key, 4) : [];
        if (buttons.length) out.buttons = buttons;
      }
      return out;
    },
    feedbackFinish(token) {
      const state = feedbackRecords.get(token);
      if (!state) return [];
      state.receive(state.observer.takeRecords()); state.observer.disconnect(); feedbackRecords.delete(token);
      return [...state.messages.values()];
    },
    feedbackCancel(token) {
      const state = feedbackRecords.get(token);
      if (state) state.observer.disconnect();
      feedbackRecords.delete(token);
    },

    // One actionability attempt for click/hover/fill/select/press/upload/
    // drag. clip: the visible part of this instance's viewport (remote frames).
    actionable(ref, action, clip, allowRelocate, historyArgs) { return actionable(ref, action, clip, allowRelocate, historyArgs); },
    // B-04: a ref's box and name for the shell's outline; never scrolls.
    cueOf(ref) {
      const { el, key, s } = find(ref);
      return { rect: box(el, key), name: cueName(s, el) };
    },
    // B-04: `type` goes to the focused element of the main document (an
    // iframe element when the focus is inside one).
    cueFocused() {
      const el = document.activeElement;
      if (!el || el === document.body || el === document.documentElement) return null;
      return { rect: box(el, ''), name: cueName(scriptFor(window), el) };
    },

    // The content box of iframe `slot` below the local frame at `rel` (index
    // path through local frames from this window), in this instance's
    // viewport, and the part of it the viewports on the way show. The Mac
    // divides by the child's own viewport size for the scale.
    frameBox(rel, slot) {
      const levels = frameAt(rel || [], slot);
      let outer = null, clip = viewRect(window);
      for (let i = 0; i < levels.length; i++) {
        const el = levels[i];
        const last = i === levels.length - 1;
        const win = last ? null : el.contentWindow;
        let m = frameMap(el, last ? 0 : win.innerWidth, last ? 0 : win.innerHeight);
        if (outer) m = { content: mapRect(outer, m.content), kx: m.kx * outer.kx, ky: m.ky * outer.ky };
        const visible = fallbackIntersectionRect(el, el.ownerDocument.defaultView);
        clip = intersect(clip, m.content);
        clip = intersect(clip, outer ? mapRect(outer, visible) : visible);
        outer = m;
      }
      return { content: outer.content, clip };
    },

    // Is (x, y) of this instance's viewport on iframe `slot` below `rel`,
    // not covered, through every level? null when it is, else what covers it.
    frameHit(rel, slot, x, y) {
      const levels = frameAt(rel || [], slot);
      let s = scriptFor(window), px = x, py = y;
      for (let i = 0; i < levels.length; i++) {
        const el = levels[i];
        const r = s.expectHitTarget({ x: px, y: py }, el);
        if (r !== 'done') {
          const { allowed } = iframeHitAllowed(el, s, px, py);
          if (allowed) return null;
          return r.hitTargetDescription;
        }
        if (i === levels.length - 1) break;
        const win = el.contentWindow;
        const m = frameMap(el, win.innerWidth, win.innerHeight);
        px = (px - m.content.x) / positiveScale(m.kx);
        py = (py - m.content.y) / positiveScale(m.ky);
        s = scriptFor(win);
      }
      return null;
    },

    // Keyboard focus is inside iframe `slot` below `rel`: at every level the
    // document's focused element is the iframe on the way (Element.focus()
    // in a frame moves the page's focused frame; this checks it did).
    frameFocused(rel, slot) {
      const levels = frameAt(rel || [], slot);
      return levels.every((el) => isElementFocusedDeep(el));
    },

    // Brings iframe `slot` below `rel` into view, then, if `point` (this
    // instance's viewport) is still outside the viewport, scrolls the
    // document so it is centered. Returns where the point is now.
    frameReveal(rel, slot, point) {
      const levels = frameAt(rel || [], slot);
      const before = api.frameBox(rel, slot).content;
      for (const el of levels) el.scrollIntoView({ block: 'nearest', inline: 'nearest', behavior: 'instant' });
      const after = api.frameBox(rel, slot).content;
      let x = point.x + after.x - before.x, y = point.y + after.y - before.y;
      if (x < 0 || y < 0 || x > innerWidth || y > innerHeight) {
        const dx = x < 0 || x > innerWidth ? x - innerWidth / 2 : 0;
        const dy = y < 0 || y > innerHeight ? y - innerHeight / 2 : 0;
        const sx = scrollX, sy = scrollY;
        window.scrollBy({ left: dx, top: dy, behavior: 'instant' });
        x -= scrollX - sx; y -= scrollY - sy;
      }
      return { x, y };
    },

    // fill after actionable(): value-typed inputs (date, color, range...) are
    // set here with input/change events; text inputs, textareas and
    // contenteditable are focused with their content selected for the
    // shell's native text input.
    fillPrepare(ref, value) {
      const { el, s } = find(ref);
      const target = s.retarget(el, 'follow-label') || el;
      const before = valueOf(target);
      let r;
      try { r = s.fill(el, String(value)); } catch (e) { fail('bad_target', `${ref} 不能填写：${e && e.message || e}`); }
      if (r === 'error:notconnected') fail('not_found', `${ref} 已从页面移除`);
      return { mode: r, empty: valueOf(target) === '', before, focused: focusedIn(target) };
    },

    // After native input. A value the page reformatted (masks, trimming) is
    // the page's answer and stays. If the input never landed (the value is
    // still the old one), set it the way React and similar frameworks observe
    // it: the prototype setter (this world never sees the page's value
    // tracker) plus input/change events; contenteditable uses execCommand.
    fillVerify(ref, value, before) {
      const { el, s } = find(ref);
      const target = s.retarget(el, 'follow-label') || el;
      value = String(value);
      const now0 = valueOf(target);
      if (now0 === value || now0 !== String(before ?? '')) return { value: now0, method: 'native' };
      if (target.isContentEditable) {
        s.selectText(target);
        const doc = target.ownerDocument;
        if (value === '') doc.execCommand('delete', false); else doc.execCommand('insertText', false, value);
      } else {
        const win = target.ownerDocument.defaultView;
        const proto = target.localName === 'textarea' ? win.HTMLTextAreaElement.prototype : win.HTMLInputElement.prototype;
        const setter = Object.getOwnPropertyDescriptor(proto, 'value').set;
        target.focus();
        setter.call(target, value);
        target.dispatchEvent(new win.InputEvent('input', { bubbles: true, composed: true, inputType: 'insertText', data: value }));
        target.dispatchEvent(new win.Event('change', { bubbles: true }));
      }
      const now = valueOf(target);
      if (now !== value) fail('fill_failed', `${ref} 填写后的值是「${now.slice(0, 200)}」，不是期望的值`);
      return { value: now, method: 'script' };
    },

    // Kept for the shell's empty-fill check and the --json reply.
    valueOf(ref) { const { el, s } = find(ref); return valueOf(s.retarget(el, 'follow-label')); },

    select(ref, values) {
      const { el, s } = find(ref);
      const target = s.retarget(el, 'follow-label');
      if (!target || target.localName !== 'select') fail('bad_target', `${ref} 不是原生 select；若快照中是 combobox，先 argo-cli browser snapshot --root @${parseRef(ref)}，按快照中可见触发器的 ref 执行 click，再用 argo-cli browser find --text "选项文本" --exact --scroll 定位并 click；可用 snapshot 找 listbox 的 ref 后加 --root 缩小范围`);
      const wanted = Array.isArray(values) ? values.map(String) : [String(values)];
      if (!target.multiple && wanted.length > 1) fail('usage', `${ref} 只能选一个值`);
      const options = Array.from(target.options);
      for (const v of wanted) {
        if (!options.some(o => o.value === v || o.label === v || o.textContent.trim() === v)) fail('usage', `${ref} 没有值或文字为「${v}」的选项`);
      }
      const picked = wanted.map(v => options.find(o => o.value === v) || options.find(o => o.label === v || o.textContent.trim() === v));
      const r = s.selectOptions(target, picked);
      if (r === 'error:optionnotenabled') fail('disabled', `${ref} 的选项被禁用`);
      if (typeof r === 'string') fail('not_found', `${ref} 选择失败：${r}`);
      return r;
    },

    // upload @eN: a file input is clicked from script (the shell's
    // evaluation counts as a user gesture), even when it is visually hidden;
    // anything else gets the shell's trusted click.
    chooseFile(ref, count) {
      const { el, s } = find(ref);
      const t = s.retarget(el, 'follow-label') || el;
      if (t.localName !== 'input' || String(t.type).toLowerCase() !== 'file') return { method: 'click' };
      if (!s.elementState(t, 'enabled').matches) fail('disabled', `${ref} 是禁用的文件输入框`);
      if (count > 1 && !t.multiple) fail('usage', `${ref} 只接受一个文件`);
      t.click();
      return { method: 'input', multiple: !!t.multiple };
    },

    focus(ref) {
      const { el, s } = find(ref);
      const target = s.retarget(el, 'follow-label') || el;
      const r = s.focusNode(target, true);
      if (r !== 'done') fail('not_found', `${ref} 已从页面移除`);
      return focusedIn(target);
    },

    // scroll [@eN] dx dy: the element's nearest scroller (or its document).
    scrollBy(ref, dx, dy) {
      const { el } = find(ref);
      const sc = scrollerOf(el);
      const doc = el.ownerDocument;
      if (sc === doc.scrollingElement || sc === doc.documentElement) {
        const win = doc.defaultView;
        win.scrollBy({ left: dx, top: dy, behavior: 'instant' });
        return { x: win.scrollX, y: win.scrollY, scroller: 'document' };
      }
      sc.scrollBy({ left: dx, top: dy, behavior: 'instant' });
      return { x: sc.scrollLeft, y: sc.scrollTop, scroller: pickLabel(sc) };
    },

    text(key) {
      const win = localWindow(key || '');
      if (!win) fail('frame_reloaded', '所在的 iframe 已重新加载或已移除');
      return win.document.body ? win.document.body.innerText : '';
    },

    hasText(text, key) {
      const win = localWindow(key || '');
      return !!win && !!win.document.body && win.document.body.innerText.includes(text);
    },

    resetCaptureScroller() {
      captureScroller = null;
      return true;
    },

    pageSize(scrollSelector = null, autoScroller = false) {
      if (scrollSelector && typeof scrollSelector === 'object') {
        autoScroller = !!scrollSelector.autoScroller;
        scrollSelector = scrollSelector.scrollSelector || null;
      }
      const winX = window.scrollX;
      const winY = window.scrollY;
      const d = document.documentElement;
      const body = document.body;
      const docW = Math.max(d.scrollWidth, window.innerWidth);
      const docH = Math.max(d.scrollHeight, body ? body.scrollHeight : 0, window.innerHeight);
      const windowMetrics = () => {
        captureScroller = null;
        return {
          width: docW,
          height: docH,
          viewportWidth: window.innerWidth,
          viewportHeight: window.innerHeight,
          scrollX: window.scrollX,
          scrollY: window.scrollY,
          windowScrollX: winX,
          windowScrollY: winY,
          scroller: 'window',
          originX: 0,
          originY: 0,
          clientWidth: window.innerWidth,
          clientHeight: window.innerHeight,
          clipX: 0,
          clipY: 0,
          clipWidth: window.innerWidth,
          clipHeight: window.innerHeight,
        };
      };
      const elementMetrics = (el, label) => {
        ensureScrollerInView(el);
        const clip = scrollportRect(el);
        if (!(clip.width >= 1 && clip.height >= 1)) {
          window.scrollTo({ left: winX, top: winY, behavior: 'instant' });
          fail('not_visible', `滚动容器不可见（尺寸为 0 或在视口外）：${label}`);
        }
        const sr = el.getBoundingClientRect();
        captureScroller = el;
        return {
          width: Math.max(el.scrollWidth, el.clientWidth, clip.width),
          height: Math.max(el.scrollHeight, el.clientHeight, clip.height),
          viewportWidth: window.innerWidth,
          viewportHeight: window.innerHeight,
          scrollX: el.scrollLeft,
          scrollY: el.scrollTop,
          windowScrollX: winX,
          windowScrollY: winY,
          scroller: 'element',
          originX: sr.left + el.clientLeft,
          originY: sr.top + el.clientTop,
          clientWidth: el.clientWidth,
          clientHeight: el.clientHeight,
          clipX: clip.x,
          clipY: clip.y,
          clipWidth: clip.width,
          clipHeight: clip.height,
        };
      };
      if (typeof scrollSelector === 'string' && scrollSelector.trim() !== '') {
        let el;
        try { el = document.querySelector(scrollSelector); } catch { fail('usage', `不是合法的 CSS 选择器：${scrollSelector}`); }
        if (!el) fail('not_found', `找不到 scrollSelector 对应的滚动容器：${scrollSelector}`);
        return isDocumentScroller(el) ? windowMetrics() : elementMetrics(el, scrollSelector);
      }
      if (autoScroller) {
        const se = document.scrollingElement;
        const dCS = getComputedStyle(d);
        const vpCS = (dCS.overflowX === 'visible' && dCS.overflowY === 'visible' && body) ? getComputedStyle(body) : dCS;
        const docScrolls = !!se && (
          (se.scrollHeight > se.clientHeight + 20 && !/(hidden|clip)/.test(vpCS.overflowY))
          || (se.scrollWidth > se.clientWidth + 20 && !/(hidden|clip)/.test(vpCS.overflowX))
        );
        if (!docScrolls) {
          const primary = detectPrimaryScroller();
          if (primary) return elementMetrics(primary, pickLabel(primary));
        }
      }
      return windowMetrics();
    },

    async scrollCaptureTarget(x, y) {
      const sc = captureScroller && captureScroller.isConnected ? captureScroller : null;
      if (sc) {
        sc.scrollTo({ left: x, top: y, behavior: 'instant' });
      } else {
        window.scrollTo({ left: x, top: y, behavior: 'instant' });
      }
      await new Promise(resolve => {
        let done = false;
        const finish = () => { if (!done) { done = true; resolve(); } };
        setTimeout(finish, 50);
        requestAnimationFrame(() => requestAnimationFrame(finish));
      });
      if (sc) return { x: sc.scrollLeft, y: sc.scrollTop };
      return { x: window.scrollX, y: window.scrollY };
    },

    // screenshot --ref / --selector (v1.24): scrolls the element into view and
    // returns its bounding box in page coordinates (top-level document CSS
    // pixels from the document origin; local frame offsets included). The
    // shell multiplies by pageZoom for view points and captures in slices
    // when the box is larger than the viewport.
    elementBox(ref) {
      const { el, key } = find(ref);
      return pageBox(el, key, ref);
    },

    // The same for a ref in a remote frame: the box in this instance's
    // viewport after scrolling it into view; the Mac maps it to the page.
    elementRect(ref) {
      const { el, key } = find(ref);
      el.scrollIntoView({ block: 'center', inline: 'center', behavior: 'instant' });
      const r = el.getBoundingClientRect();
      if (!(r.width > 0 && r.height > 0)) fail('not_visible', `${ref} 不可见（尺寸为 0 或未渲染）`);
      return toInstance(key, { x: r.left, y: r.top, width: r.width, height: r.height });
    },

    // First match of a CSS selector in the top document; `matches` tells the
    // Agent when the selector was ambiguous. Inner-scroll-container aware so
    // tall cards inside 100vh SPA shells are measured in the scroller's full
    // content space without clipping.
    selectorBox(selector, scrollSelector = null) {
      let all;
      try { all = document.querySelectorAll(selector); } catch { fail('usage', `不是合法的 CSS 选择器：${selector}`); }
      if (!all.length) fail('not_found', `找不到选择器对应的元素：${selector}`);
      const el = all[0];
      let sc = null;
      if (typeof scrollSelector === 'string' && scrollSelector.trim() !== '') {
        try { sc = document.querySelector(scrollSelector); } catch { fail('usage', `不是合法的 CSS 选择器：${scrollSelector}`); }
        if (!sc) fail('not_found', `找不到 scrollSelector 对应的滚动容器：${scrollSelector}`);
        if (!isDocumentScroller(sc) && !containsDeep(sc, el)) {
          fail('usage', `选择器 ${selector} 不在 scrollSelector（${scrollSelector}）内`);
        }
      } else {
        sc = enclosingScrollerOf(el);
      }
      if (sc && !isDocumentScroller(sc)) {
        const winX = window.scrollX;
        const winY = window.scrollY;
        if (el !== sc) {
          const pre = el.getBoundingClientRect();
          if (!(pre.width > 0 && pre.height > 0)) fail('not_visible', `${selector} 不可见（尺寸为 0 或未渲染）`);
        }
        ensureScrollerInView(sc);
        const clip = scrollportRect(sc);
        if (!(clip.width >= 1 && clip.height >= 1)) {
          window.scrollTo({ left: winX, top: winY, behavior: 'instant' });
          fail('not_visible', `${selector} 所在的滚动容器不可见（尺寸为 0 或未渲染）`);
        }
        const sr = sc.getBoundingClientRect();
        const originX = sr.left + sc.clientLeft;
        const originY = sr.top + sc.clientTop;
        let x, y, width, height;
        if (el === sc) {
          x = 0;
          y = 0;
          width = Math.max(sc.scrollWidth, sc.clientWidth);
          height = Math.max(sc.scrollHeight, sc.clientHeight);
        } else {
          const er = el.getBoundingClientRect();
          if (!(er.width > 0 && er.height > 0)) {
            window.scrollTo({ left: winX, top: winY, behavior: 'instant' });
            fail('not_visible', `${selector} 不可见（尺寸为 0 或未渲染）`);
          }
          x = er.left - originX + sc.scrollLeft;
          y = er.top - originY + sc.scrollTop;
          width = er.width;
          height = er.height;
        }
        captureScroller = sc;
        return {
          x,
          y,
          width,
          height,
          devicePixelRatio: window.devicePixelRatio,
          scroller: 'element',
          originX,
          originY,
          clientWidth: sc.clientWidth,
          clientHeight: sc.clientHeight,
          clipX: clip.x,
          clipY: clip.y,
          clipWidth: clip.width,
          clipHeight: clip.height,
          contentWidth: Math.max(sc.scrollWidth, sc.clientWidth, clip.width),
          contentHeight: Math.max(sc.scrollHeight, sc.clientHeight, clip.height),
          scrollX: sc.scrollLeft,
          scrollY: sc.scrollTop,
          matches: all.length,
        };
      }
      captureScroller = null;
      return {
        ...pageBox(el, '', selector),
        scroller: 'window',
        originX: 0,
        originY: 0,
        clientWidth: window.innerWidth,
        clientHeight: window.innerHeight,
        clipX: 0,
        clipY: 0,
        clipWidth: window.innerWidth,
        clipHeight: window.innerHeight,
        matches: all.length,
      };
    },

    // Hide distracting chrome (sidebars, banners, floating widgets) in an
    // ephemeral offscreen capture view so main content expands to full width.
    hideSelectors(selectors) {
      if (!Array.isArray(selectors)) fail('usage', 'hideSelectors 应为 CSS 选择器数组');
      const clean = [];
      const rules = [];
      for (const raw of selectors) {
        const sel = typeof raw === 'string' ? raw.trim() : '';
        if (!sel) fail('usage', 'hideSelectors 不能包含空的选择器');
        try { document.querySelectorAll(sel); } catch { fail('usage', `不是合法的 CSS 选择器：${sel}`); }
        let selectorText = '';
        try {
          const probe = new CSSStyleSheet();
          probe.insertRule(`${sel}\n{ display: none !important; }`, 0);
          const rule = probe.cssRules[0];
          const ok = probe.cssRules.length === 1
            && rule
            && rule.type === CSSRule.STYLE_RULE
            && (!rule.cssRules || rule.cssRules.length === 0)
            && rule.style.length === 1
            && rule.style.getPropertyValue('display') === 'none'
            && rule.style.getPropertyPriority('display') === 'important';
          if (!ok) fail('usage', `不是合法的 CSS 选择器：${sel}`);
          selectorText = rule.selectorText;
        } catch (err) {
          if (err && err.__loomCode) throw err;
          fail('usage', `不是合法的 CSS 选择器：${sel}`);
        }
        clean.push(sel);
        rules.push(`${selectorText} { display: none !important; }`);
      }
      const prev = document.getElementById('__loom_hide_selectors');
      if (prev) prev.remove();
      if (!clean.length) return 0;
      const matched = new Set();
      for (const sel of clean) {
        for (const el of document.querySelectorAll(sel)) matched.add(el);
      }
      const style = document.createElement('style');
      style.id = '__loom_hide_selectors';
      (document.head || document.documentElement).appendChild(style);
      if (style.sheet) {
        try {
          for (const ruleText of rules) {
            style.sheet.insertRule(ruleText, style.sheet.cssRules.length);
          }
        } catch {
          // Strict CSP fallback uses inline style below.
        }
      }
      for (const el of matched) {
        if (getComputedStyle(el).display !== 'none') {
          el.style.setProperty('display', 'none', 'important');
        }
      }
      void document.documentElement.offsetHeight;
      window.dispatchEvent(new Event('resize'));
      return matched.size;
    },

    // Taint-safe readiness snapshot for SPA hydration and ECharts/Canvas settle.
    settleState(selector = null, includeCanvases = true) {
      let targetReady = false;
      if (typeof selector === 'string' && selector.trim() !== '') {
        try {
          const el = document.querySelector(selector);
          if (el) {
            const r = el.getBoundingClientRect();
            targetReady = r.width > 0 && r.height > 0;
          }
        } catch {
          targetReady = false;
        }
      } else {
        const body = document.body;
        targetReady = document.readyState !== 'loading'
          && !!body
          && (((body.innerText || '').trim().length > 0) || body.querySelectorAll('canvas,svg,img,table').length > 0);
      }
      const sc = captureScroller && captureScroller.isConnected ? captureScroller : null;
      const d = document.documentElement;
      const scrollWidth = sc
        ? Math.max(sc.scrollWidth, sc.clientWidth)
        : Math.max(d.scrollWidth, window.innerWidth);
      const scrollHeight = sc
        ? Math.max(sc.scrollHeight, sc.clientHeight)
        : Math.max(d.scrollHeight, document.body ? document.body.scrollHeight : 0, window.innerHeight);
      let canvasCount = 0;
      let nonEmptyCanvasCount = 0;
      if (includeCanvases) {
        for (const canvas of document.querySelectorAll('canvas')) {
          const r = canvas.getBoundingClientRect();
          if (!(r.width > 0 && r.height > 0 && canvas.width > 0 && canvas.height > 0)) continue;
          canvasCount++;
          if (isCanvasNonEmpty(canvas)) nonEmptyCanvasCount++;
        }
      }
      return {
        targetReady,
        scrollWidth: Math.round(scrollWidth),
        scrollHeight: Math.round(scrollHeight),
        canvasCount,
        nonEmptyCanvasCount,
      };
    },

    // What --wait-idle waits for besides fetch/XHR (counted by netidle.js in
    // the page world): the load, webfonts, images that are still loading and
    // new resource timing entries.
    idleState() {
      const vh = window.innerHeight, vw = window.innerWidth;
      let images = 0;
      for (const img of document.images) {
        if (img.complete || !(img.currentSrc || img.src)) continue;
        // A lazy image far off screen never loads; it does not block idle.
        if (img.loading === 'lazy') {
          const r = img.getBoundingClientRect();
          if (r.bottom < 0 || r.top > vh || r.right < 0 || r.left > vw) continue;
        }
        images++;
      }
      return {
        ready: document.readyState === 'complete',
        fonts: document.fonts ? document.fonts.status : 'loaded',
        images,
        resources: performance.getEntriesByType('resource').length,
      };
    },

    // Stitched captures (screenshot --full, or a region taller than the
    // viewport) would repeat fixed headers and sticky bars in every slice:
    // after the first row the shell hides them, then restores them.
    hideFixed() {
      if (hidden.length) return hidden.length;
      const seen = new Set();
      const toHide = [];
      const collect = (el) => {
        if (seen.has(el)) return;
        seen.add(el);
        toHide.push([el, el.style.getPropertyValue('visibility'), el.style.getPropertyPriority('visibility')]);
      };
      const sc = captureScroller && captureScroller.isConnected ? captureScroller : null;
      if (sc) {
        const clip = scrollportRect(sc);
        for (const el of sc.querySelectorAll('*')) {
          const pos = getComputedStyle(el).position;
          if (pos === 'sticky' || pos === 'fixed') collect(el);
        }
        for (const el of document.querySelectorAll('body *')) {
          if (el === sc || containsDeep(el, sc)) continue;
          const pos = getComputedStyle(el).position;
          if (pos !== 'fixed') continue;
          const r = el.getBoundingClientRect();
          const hit = intersect({ x: r.left, y: r.top, width: r.width, height: r.height }, clip);
          if (hit.width > 0 && hit.height > 0) collect(el);
        }
      } else {
        for (const el of document.querySelectorAll('body *')) {
          const pos = getComputedStyle(el).position;
          if (pos !== 'fixed' && pos !== 'sticky') continue;
          collect(el);
        }
      }
      for (const entry of toHide) {
        hidden.push(entry);
        entry[0].style.setProperty('visibility', 'hidden', 'important');
      }
      return hidden.length;
    },

    restoreFixed() {
      for (const [el, value, priority] of hidden) {
        if (value) el.style.setProperty('visibility', value, priority); else el.style.removeProperty('visibility');
      }
      const n = hidden.length;
      hidden = [];
      return n;
    },

    // The user picks an element to send to an Agent (toolbar 选取元素). The
    // shell draws the highlight natively and swallows the mouse, so the page
    // gets no event and no style change; these only read. x, y are this
    // instance's viewport CSS pixels. Over a remote iframe the answer is
    // `frame` (its path and content box) and the Mac asks that frame.
    pickAt(x, y, remote) {
      const hit = pickTarget(x, y, new Set(remote || []));
      if (!hit) return null;
      const out = { rect: (r => [r.x, r.y, r.width, r.height])(pickRect(hit)), label: pickLabel(hit.el), key: hit.key };
      if (hit.remote) out.frame = hit.remote;
      return out;
    },

    // FT42-03: a picked table (or a cell/row of one, or an ARIA grid/table)
    // read as TSV: the header and at most 500 rendered rows, cell text only.
    pickTable(el) { return pickTable(el); },

    // ctx {remote, prefix: the Mac's name for the frame pickAt reported}.
    pickInfo(x, y, ctx = {}) {
      const hit = pickTarget(x, y, new Set(ctx.remote || []));
      if (!hit) return null;
      const el = hit.el, r = pickRect(hit);
      const s = scriptFor(el.ownerDocument.defaultView);
      let role = '', name = '';
      try { role = s.utils.getAriaRole(el) || ''; name = s.utils.getElementAccessibleName(el, false) || ''; } catch { /* not in the a11y tree */ }
      const cs = el.ownerDocument.defaultView.getComputedStyle(el);
      const styles = [];
      for (const k of PICK_STYLES) {
        const v = cs.getPropertyValue(k);
        if (v && (k === 'display' || k === 'position' || !PICK_DEFAULTS.has(v))) styles.push([k, v]);
      }
      const html = el.outerHTML;
      const prefix = hit.key === (ctx.key || '') ? ctx.prefix : undefined;
      return {
        url: location.href,
        title: document.title,
        frameURL: el.ownerDocument !== document ? el.ownerDocument.location.href : undefined,
        ref: prefix !== undefined ? refFor(el, prefix, hit.key) : undefined,
        key: hit.key,
        selectorPath: selectorSteps(el),
        shadow: el.getRootNode() !== el.ownerDocument,
        html: html.length > 65536 ? html.slice(0, 65536) : html,
        styles,
        rect: { x: r.x, y: r.y, width: r.width, height: r.height },
        tag: el.localName,
        classes: [...el.classList].slice(0, 8),
        role, name: name.slice(0, 200),
        label: pickLabel(el),
        password: el.localName === 'input' && el.type === 'password',
        dpr: window.devicePixelRatio || 1,
        table: pickTable(el) || undefined,
      };
    },

    // Visible ref boxes from the last snapshot (this instance's own and
    // local frames), for screenshot --annotate.
    boxes(limit) {
      const out = [];
      const sc = captureScroller && captureScroller.isConnected ? captureScroller : null;
      const clip = sc ? scrollportRect(sc) : viewRect(window);
      for (const ref of lastSnapshotRefs) {
        if (out.length >= (limit || 300)) break;
        const info = refInfo.get(ref);
        const el = info && info.element.deref();
        if (!el || !el.isConnected) continue;
        let b;
        try {
          if (sc) {
            const topEl = info.key ? localChain(info.key)[0] : el;
            if (!containsDeep(sc, topEl)) continue;
          }
          b = box(el, info.key);
        } catch { continue; }
        if (!b || b.x + b.width <= clip.x || b.y + b.height <= clip.y || b.x >= clip.x + clip.width || b.y >= clip.y + clip.height) continue;
        out.push({ ref, ...b });
      }
      return out;
    },
  };
  // Exposed for the BrowserJS tests only; the shell never calls these.
  api._diffLines = diffLines;
  Object.freeze(api);
  Object.defineProperty(globalThis, '__loomAgent', { value: api, configurable: false, writable: false });
})();
