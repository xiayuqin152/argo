// Browser-free Quick Open fixture: generic DOM focus/removal, selectors and
// event propagation. Product handlers are imported by quick-open-ime.vm.mjs.
export function createDOM() {
  let document, window;
  class Target {
    listeners = new Map();
    addEventListener(type, fn, options = false) {
      const capture = options === true || !!options?.capture;
      const list = this.listeners.get(type) || [];
      if (!list.some(x => x.fn === fn && x.capture === capture)) list.push({ fn, capture });
      this.listeners.set(type, list);
    }
    removeEventListener(type, fn, options = false) {
      const capture = options === true || !!options?.capture;
      this.listeners.set(type, (this.listeners.get(type) || []).filter(x => x.fn !== fn || x.capture !== capture));
    }
  }
  const dataName = x => x.slice(5).replace(/-([a-z])/g, (_, c) => c.toUpperCase());
  function partMatch(node, raw) {
    if (!(node instanceof Node) || node.nodeType !== 1) return false;
    let s = raw.trim();
    if (s.includes(':disabled')) {
      if (!node.disabled && !node.closest('fieldset[disabled]')) return false;
      s = s.replace(':disabled', '');
    }
    const negatives = [...s.matchAll(/:not\(([^()]*)\)/g)].map(m => m[1]);
    s = s.replace(/:not\([^()]*\)/g, '');
    if (negatives.some(n => partMatch(node, n))) return false;
    const attrs = [...s.matchAll(/\[([\w-]+)(?:([~^$*|]?=)["']?([^\]"']*)["']?)?\]/g)];
    s = s.replace(/\[[^\]]*\]/g, '');
    for (const [, name, op, value] of attrs) {
      const got = node.getAttribute(name);
      if (got === null) return false;
      if (op === '=' && got !== value) return false;
      if (op === '^=' && !got.startsWith(value)) return false;
    }
    const tag = s.match(/^[\w-]+/);
    if (tag && node.tagName.toLowerCase() !== tag[0].toLowerCase()) return false;
    for (const m of s.matchAll(/([.#])([\w-]+)/g)) {
      if (m[1] === '#' ? node.id !== m[2] : !node.classList.contains(m[2])) return false;
    }
    return true;
  }
  function matches(node, selector, scope = null) {
    return selector.split(',').some(group => {
      let s = group.trim();
      if (s.startsWith(':scope > ')) return node.parentNode === scope && partMatch(node, s.slice(9));
      const parts = s.split(/\s+/);
      if (!partMatch(node, parts.pop())) return false;
      let ancestor = node.parentNode;
      while (parts.length) {
        const part = parts.pop();
        while (ancestor && !partMatch(ancestor, part)) ancestor = ancestor.parentNode;
        if (!ancestor) return false;
        ancestor = ancestor.parentNode;
      }
      return true;
    });
  }
  class Node extends Target {
    constructor(tag, text = null) {
      super();
      this.tagName = tag.toUpperCase(); this.nodeName = this.tagName;
      this.nodeType = text === null ? 1 : 3; this._text = text;
      this.parentNode = null; this.childNodes = []; this.attrs = new Map();
      this.dataset = {}; this.value = ''; this.style = { setProperty() {}, removeProperty() {} };
      this.classList = {
        contains: name => this.className.split(/\s+/).includes(name),
        add: (...names) => { this.className = [...new Set([...this.className.split(/\s+/).filter(Boolean), ...names])].join(' '); },
        remove: (...names) => { this.className = this.className.split(/\s+/).filter(n => !names.includes(n)).join(' '); },
        toggle: (name, force) => { const on = force ?? !this.classList.contains(name); this.classList[on ? 'add' : 'remove'](name); return on; },
      };
    }
    get children() { return this.childNodes.filter(n => n.nodeType === 1); }
    get isConnected() { for (let p = this; p; p = p.parentNode) if (p === document) return true; return false; }
    get id() { return this.getAttribute('id') || ''; }
    set id(v) { this.setAttribute('id', v); }
    get className() { return this.getAttribute('class') || ''; }
    set className(v) { this.setAttribute('class', v); }
    get hidden() { return this.attrs.has('hidden'); }
    set hidden(v) { v ? this.setAttribute('hidden', '') : this.removeAttribute('hidden'); }
    get disabled() { return this.attrs.has('disabled'); }
    set disabled(v) { v ? this.setAttribute('disabled', '') : this.removeAttribute('disabled'); }
    get checked() { return this.attrs.has('checked'); }
    set checked(v) { v ? this.setAttribute('checked', '') : this.removeAttribute('checked'); }
    get type() { return this.getAttribute('type') || (this.tagName === 'INPUT' ? 'text' : ''); }
    get tabIndex() { return Number(this.getAttribute('tabindex') ?? -1); }
    set tabIndex(v) { this.setAttribute('tabindex', v); }
    get offsetParent() { for (let p = this; p && p !== document; p = p.parentNode) if (p.hidden || p.style.display === 'none') return null; return this.isConnected && this.type !== 'hidden' ? (this.parentNode || document.body) : null; }
    get textContent() { return this.nodeType === 3 ? this._text : this.childNodes.map(n => n.textContent).join(''); }
    set textContent(v) { this.replaceChildren(...(String(v) ? [String(v)] : [])); }
    setAttribute(k, v) { this.attrs.set(k, String(v)); if (k.startsWith('data-')) this.dataset[dataName(k)] = String(v); if (k === 'value') this.value = String(v); }
    getAttribute(k) { if (k.startsWith('data-') && Object.hasOwn(this.dataset, dataName(k))) return this.dataset[dataName(k)]; return this.attrs.has(k) ? this.attrs.get(k) : null; }
    removeAttribute(k) { this.attrs.delete(k); if (k.startsWith('data-')) delete this.dataset[dataName(k)]; }
    append(...items) { for (const item of items) { const n = item instanceof Node ? item : new Node('#text', String(item)); if (n.nodeType === 11) { this.append(...[...n.childNodes]); continue; } if (n.parentNode) n.remove(); this.childNodes.push(n); n.parentNode = this; } }
    prepend(...items) { const old = [...this.childNodes]; this.childNodes = []; this.append(...items); for (const n of old) { this.childNodes.push(n); n.parentNode = this; } }
    replaceChildren(...items) { for (const n of [...this.childNodes]) n.remove(); this.append(...items); }
    contains(n) { for (let p = n; p; p = p.parentNode) if (p === this) return true; return false; }
    remove() { if (this.contains(document.activeElement)) document.activeElement = document.body; if (this.parentNode) { const at = this.parentNode.childNodes.indexOf(this); if (at >= 0) this.parentNode.childNodes.splice(at, 1); this.parentNode = null; } }
    matches(s) { return matches(this, s); }
    closest(s) { for (let p = this; p instanceof Node; p = p.parentNode) if (matches(p, s)) return p; return null; }
    querySelectorAll(s) { const out = []; const walk = p => { for (const n of p.childNodes || []) { if (matches(n, s, this)) out.push(n); walk(n); } }; walk(this); return out; }
    querySelector(s) { return this.querySelectorAll(s)[0] || null; }
    focus() {
      if (!this.isConnected || this.matches(':disabled') || this.offsetParent === null || ['hidden', 'collapse'].includes(getComputedStyle(this).visibility)) return;
      if (!['INPUT', 'BUTTON', 'SELECT', 'TEXTAREA', 'IFRAME'].includes(this.tagName) && !this.attrs.has('tabindex') && !this.attrs.has('href')) return;
      const prev = document.activeElement;
      if (prev === this) return;
      document.activeElement = this;
      if (prev && prev !== document.body) dispatch(prev, 'focusout', { relatedTarget: this });
      dispatch(this, 'focusin', { relatedTarget: prev });
    }
    click() { if (!this.disabled) dispatch(this, 'click'); }
    setSelectionRange(start, end) { this.selectionStart = start; this.selectionEnd = end; }
    scrollIntoView() {}
    getBoundingClientRect() { return { left: 0, top: 0, right: 600, bottom: 400, width: 600, height: 400 }; }
  }
  document = new Node('#document');
  document.nodeType = 9;
  document.createElement = tag => new Node(tag);
  document.createElementNS = (_ns, tag) => new Node(tag);
  document.createTextNode = text => new Node('#text', text);
  document.createDocumentFragment = () => { const n = new Node('#fragment'); n.nodeType = 11; return n; };
  document.getElementById = id => document.querySelector('#' + id);
  document.body = new Node('body'); document.append(document.body); document.activeElement = document.body;
  const overlays = new Node('div'); overlays.id = 'overlays'; document.body.append(overlays);
  window = new Target();
  function dispatch(target, type, init = {}) {
    const event = { type, target, key: '', code: '', keyCode: 0, metaKey: false, ctrlKey: false, shiftKey: false, altKey: false, isComposing: false, repeat: false,
      defaultPrevented: false, stopped: false, immediate: false,
      preventDefault() { this.defaultPrevented = true; }, stopPropagation() { this.stopped = true; }, stopImmediatePropagation() { this.stopped = this.immediate = true; }, ...init };
    const path = []; for (let n = target; n; n = n.parentNode) path.push(n); path.push(window);
    const invoke = (owner, capture) => { event.currentTarget = owner; for (const l of [...(owner.listeners.get(type) || [])]) { if (l.capture === capture) l.fn(event); if (event.immediate) break; } };
    for (const owner of path.slice().reverse()) { invoke(owner, true); if (event.stopped) return event; }
    for (const owner of path) { invoke(owner, false); if (event.stopped) break; }
    return event;
  }
  const saved = new Map();
  const storage = { getItem: k => saved.get(k) ?? null, setItem: (k, v) => saved.set(k, String(v)), removeItem: k => saved.delete(k), key: i => [...saved.keys()][i] ?? null, get length() { return saved.size; } };
  function getComputedStyle(node) {
    for (let p = node; p && p !== document; p = p.parentNode) {
      if (p.style.visibility) return { visibility: p.style.visibility };
    }
    return { visibility: 'visible' };
  }
  return { document, window, Node, dispatch, storage, getComputedStyle };
}
