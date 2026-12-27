// Small shared helpers: DOM builder, icons, CLI logos, paths, storage, events.

import { cliIcon } from './clis.js';
import { CLI_BRAND_PATHS } from './cli-brand-icons.js';
import { count } from './perf.js';
import { hydratePageState, mirrorWrite } from './page-state.js';
import { whenText, relText, waitText, fullText, overnight } from './time-text.js';

export const isMac = /Mac|iPhone|iPad/.test(navigator.platform || navigator.userAgent);
export const modKey = isMac ? '⌘' : 'Ctrl+';

// h('div.cls#id', {attrs}, ...children)
// `key` is not written to the DOM: it names the element among its siblings for
// morph(). `on<type>` handlers go into `el._on`, behind one shared listener per
// type, so morph() can swap in a later render's closures.
export function h(sel, attrs, ...kids) {
  const parsed = parseSel(sel);
  const el = document.createElement(parsed.tag);
  if (parsed.cls) {
    if (typeof HTMLElement === 'function' && el instanceof HTMLElement) el.className = parsed.cls;
    else for (const c of parsed.clsList) el.classList.add(c);
  }
  if (parsed.id) el.id = parsed.id;
  if (attrs && (typeof attrs !== 'object' || attrs instanceof Node || Array.isArray(attrs))) { kids.unshift(attrs); attrs = null; }
  if (attrs) {
    for (const k in attrs) {
      if (!Object.hasOwn(attrs, k)) continue;
      const v = attrs[k];
      // draggable is enumerated. An empty attribute uses the default
      // (off for file rows and on for images), reversing both intentions.
      if (k === 'draggable' && typeof v === 'boolean') { el.draggable = v; continue; }
      if (v === undefined || v === null || v === false) continue;
      if (k === 'key') el._key = String(v);
      else if (k.startsWith('on') && typeof v === 'function') listen(el, k.slice(2).toLowerCase(), v);
      else if (k === 'class') el.className += (el.className ? ' ' : '') + v;
      else if (k === 'style' && typeof v === 'object') {
        for (const sk in v) {
          if (!Object.hasOwn(v, sk)) continue;
          const sv = v[sk];
          if (sk.startsWith('--')) el.style.setProperty(sk, sv); else el.style[sk] = sv;
        }
      }
      else if (k === 'dataset') Object.assign(el.dataset, v);
      else if (k === 'text') el.textContent = v;
      else el.setAttribute(k, v === true ? '' : v);
    }
  }
  if (kids.length) append(el, kids);
  return el;
}
const SEL_CACHE = new Map();
function parseSel(sel) {
  let parsed = SEL_CACHE.get(sel);
  if (parsed) return parsed;
  const m = sel.match(/^([a-z0-9-]+)?((?:[.#][\w-]+)*)$/i);
  const tag = m?.[1] || 'div';
  let id = '';
  const clsList = [];
  const rest = m?.[2] || '';
  if (rest) {
    for (const part of rest.match(/[.#][\w-]+/g) || []) {
      const name = part.slice(1);
      if (part[0] === '.') { if (!clsList.includes(name)) clsList.push(name); }
      else id = name;
    }
  }
  parsed = { tag, id, cls: clsList.join(' '), clsList };
  if (SEL_CACHE.size < 4096) SEL_CACHE.set(sel, parsed);
  return parsed;
}
function append(el, kids) {
  const hasAppendChild = typeof el.appendChild === 'function';
  if (kids.length === 1) {
    const k = kids[0];
    if (k === null || k === undefined || k === false) return;
    if (!Array.isArray(k)) {
      if (k instanceof Node) {
        if (hasAppendChild) el.appendChild(k);
        else el.append(k);
      } else {
        const s = String(k);
        if (hasAppendChild && s && 'firstChild' in el && !el.firstChild) el.textContent = s;
        else {
          const t = document.createTextNode(s);
          if (hasAppendChild) el.appendChild(t);
          else el.append(t);
        }
      }
      return;
    }
  }
  for (let i = 0; i < kids.length; i++) {
    const k = kids[i];
    if (k === null || k === undefined || k === false) continue;
    if (Array.isArray(k)) append(el, k);
    else {
      const n = k instanceof Node ? k : document.createTextNode(String(k));
      if (hasAppendChild) el.appendChild(n);
      else el.append(n);
    }
  }
}
// put(el, ...kids) replaces el's children by h()'s rule: null, undefined and
// false are skipped. Native append/replaceChildren write them as the text
// "null" (WOW-01), so a `cond ? node : null` child goes through put().
export function put(el, ...kids) {
  el.replaceChildren();
  append(el, kids);
  return el;
}
export function memoChildren(el, previous, signature, build) {
  el._childrenSignature = signature;
  if (signature !== undefined && previous?._childrenSignature === signature) el._buildChildren = build;
  else append(el, [build()]);
  return el;
}

function buildChildren(el) {
  if (!el._buildChildren) return;
  const build = el._buildChildren;
  el._buildChildren = undefined;
  append(el, [build()]);
}

function buildSubtree(el) {
  buildChildren(el);
  for (const child of el.childNodes || []) buildSubtree(child);
}
export const $ = (sel, root = document) => root.querySelector(sel);
export const $$ = (sel, root = document) => [...root.querySelectorAll(sel)];

// ---------- keep what did not change ----------
// A surface rebuilt on every event swaps the element under the pointer each
// time. WebKit then drops :hover until its next fake mouse move, and a focused
// or animated node starts over. `patchChildren` rebuilds `parent` from freshly
// built nodes but keeps each current child that already shows what its
// replacement shows. A kept node keeps the handlers it was built with (moving
// an element does not change what its handler captured), so a node may only be
// kept when it is stamped with what those handlers captured and the DOM cannot
// show; an unstamped node is always replaced.
let stampMisses = 0;
export function stamp(node, ...captured) {
  if (!captured.length) { node._sig = '[]'; return node; }
  try { node._sig = JSON.stringify(captured); } catch { node._sig = 'unstampable' + (++stampMisses); }
  return node;
}
// Nodes whose handlers capture nothing the DOM does not show (module functions,
// fixed commands, plain icons): what they show is all there is to compare.
export const inert = (nodes) => nodes.filter(Boolean).map((n) => stamp(n));
// Controls hold state the DOM equality below cannot see.
const STATEFUL = 'input, textarea, select, canvas, video, iframe, [contenteditable]';
const STATEFUL_TAGS = new Set(['INPUT', 'TEXTAREA', 'SELECT', 'CANVAS', 'VIDEO', 'IFRAME', 'input', 'textarea', 'select', 'canvas', 'video', 'iframe']);
function isStateful(el) {
  if (STATEFUL_TAGS.has(el.tagName)) return true;
  if (typeof el.hasAttribute === 'function' ? el.hasAttribute('contenteditable') : el.getAttribute('contenteditable') !== null) return true;
  return el.firstElementChild !== null && el.childNodes.length > 0 && Boolean(el.querySelector(STATEFUL));
}
export function patchChildren(parent, next, { scroll = null } = {}) {
  // Fast path: exact identity match in place (no-op render).
  const raw = parent.childNodes;
  if (raw.length === next.length) {
    let exact = true;
    for (let i = 0; i < next.length; i++) {
      if (raw[i] !== next[i]) { exact = false; break; }
    }
    if (exact) {
      for (let i = 0; i < next.length; i++) count('patch.same');
      return next.slice();
    }
  }
  // Match first, touching nothing: an existing child (a persistent node, like
  // a status item that outlives its renders) stands in for itself wherever it
  // moved; the rest take the first later current child that can stand in for
  // them. Identity first keeps a reordered list to moving the few nodes that
  // crossed another one, instead of rebuilding everything between their old
  // and new places (F2, uxload1: a row moving up re-created ~20 rows).
  const olds = Array.from(raw);
  const matched = new Array(next.length).fill(null);
  const used = new Set();
  const taken = new Array(olds.length).fill(false);
  const positions = new Map();
  for (let i = 0; i < olds.length; i++) positions.set(olds[i], i);
  for (let i = 0; i < next.length; i++) {
    const node = next[i];
    const at = positions.get(node);
    if (at === undefined || taken[at]) continue;
    matched[i] = node; used.add(node); taken[at] = true;
  }
  let from = 0;
  let bySig = null;
  let stateful = null;
  for (let i = 0; i < next.length; i++) {
    if (matched[i]) { count('patch.same'); continue; }
    const node = next[i];
    if (!olds.length || !node || node.nodeType !== 1 || node._sig === undefined) continue;
    if (!bySig) {
      bySig = new Map();
      for (let j = 0; j < olds.length; j++) {
        if (taken[j]) continue;
        const old = olds[j];
        if (old.nodeType !== 1 || old._sig === undefined) continue;
        const key = `${old.tagName}\0${old._sig}`;
        let b = bySig.get(key);
        if (!b) { b = { indices: [], head: 0 }; bySig.set(key, b); }
        b.indices.push(j);
      }
    }
    const bucket = bySig.get(`${node.tagName}\0${node._sig}`);
    if (!bucket) continue;
    const { indices } = bucket;
    while (bucket.head < indices.length && (indices[bucket.head] < from || taken[indices[bucket.head]] || (stateful && stateful[indices[bucket.head]] === 2))) bucket.head++;
    for (let k = bucket.head; k < indices.length; k++) {
      const j = indices[k];
      if (taken[j] || (stateful && stateful[j] === 2)) continue;
      const old = olds[j];
      if (old === node || old._sig !== node._sig || !old.isEqualNode(node)) continue;
      if (!stateful) stateful = new Uint8Array(olds.length);
      if (stateful[j] === 0) stateful[j] = isStateful(old) ? 2 : 1;
      if (stateful[j] === 2) {
        if (k === bucket.head) bucket.head = k + 1;
        continue;
      }
      matched[i] = old; used.add(old); taken[j] = true; from = j + 1;
      bucket.head = k + 1;
      count('patch.kept');
      break;
    }
  }
  if (olds.length === next.length) {
    let unchanged = true;
    for (let i = 0; i < olds.length; i++) {
      if (matched[i] !== olds[i]) { unchanged = false; break; }
    }
    if (unchanged) return matched;
  }
  // WebKit has no overflow-anchor: where the user has scrolled, keep the first
  // visible row where it was on screen when the order changes.
  const anchor = scroll && scrollAnchor(scroll, parent);
  const active = parent.contains(document.activeElement) ? document.activeElement : null;
  for (const old of olds) if (!used.has(old)) { old.remove(); count('patch.removed'); }
  // Place from the end. The longest run of matched children already in the
  // new relative order stays where it is; only the nodes that are not in that
  // run are moved. A node moving from the end to the front therefore moves
  // only itself, instead of re-attaching every node in between (F2, uxload1:
  // one row bubbling up re-inserted the whole visible segment).
  const stay = longestInOrder(matched, olds, positions);
  let cursor = null;
  for (let i = next.length - 1; i >= 0; i--) {
    const node = matched[i] || next[i];
    if (!matched[i] || (stay && !stay.has(matched[i]))) {
      parent.insertBefore(node, cursor);
      if (!matched[i]) count('patch.swapped'); else count('patch.moved');
    }
    cursor = node;
  }
  if (active && active.isConnected && document.activeElement !== active) active.focus({ preventScroll: true });
  if (anchor && anchor.node.isConnected) {
    const moved = anchor.node.getBoundingClientRect().top - anchor.top;
    if (moved) anchor.scroller.scrollTop += moved;
  }
  return next.map((node, i) => matched[i] || node); // the children now in place of `next`
}

// longestInOrder is the set of matched children whose current order already
// fits `next` (the longest increasing run of their positions in `olds`): they
// can stay, and everything else has to move. Returns null when every matched
// child is already in strictly increasing order.
function longestInOrder(matched, olds, at) {
  const seq = [];
  let last = -1;
  let ordered = true;
  for (let i = 0; i < matched.length; i++) {
    const node = matched[i];
    const idx = node ? at.get(node) : undefined;
    if (idx !== undefined) {
      if (idx <= last) ordered = false;
      last = idx;
      seq.push(idx);
    }
  }
  if (ordered) return null;
  const tails = [], prev = new Array(seq.length);
  for (let i = 0; i < seq.length; i++) {
    const v = seq[i];
    let a = 0, b = tails.length;
    while (a < b) { const c = (a + b) >> 1; if (seq[tails[c]] < v) a = c + 1; else b = c; }
    prev[i] = a > 0 ? tails[a - 1] : -1;
    tails[a] = i;
  }
  const keep = new Set();
  for (let i = tails.length ? tails[tails.length - 1] : -1; i >= 0; i = prev[i]) keep.add(olds[seq[i]]);
  return keep;
}

// scrollAnchor is the first node of parent visible in scroller right now.
// A list scrolled to the top anchors nothing: new rows above should show.
function scrollAnchor(scroller, parent) {
  if (scroller.scrollTop <= 0) return null;
  const box = scroller.getBoundingClientRect();
  if (!box.height) return null;
  for (const node of parent.children) {
    const r = node.getBoundingClientRect();
    if (r.bottom > box.top && r.top < box.bottom) return { scroller, node, top: r.top };
  }
  return null;
}

// ---------- morph: update in place by key ----------
// `morph(parent, next)` lines freshly built nodes (h() output) up with the
// current children of `parent` and edits those in place: only attributes and
// text that differ are written and matched elements stay the same objects, so
// focus, a selection, a dirty input's draft, :hover and scroll survive a redraw.
// Children match by `key` (unique among siblings; a repeated key is reported
// and treated as no key), the rest by tag name in order among the unkeyed
// ones. A different tag is a new node. A `next` entry that already is a child
// of `parent` (a status item that outlives its renders) stays as it is and is
// only moved.
//
// Handlers: h() puts one shared listener per event type on an element and keeps
// the functions in `el._on`. morph copies `_on`, `_x` (an element's other
// per-render fields), `_tick` and `_key` from the fresh element, so a kept element runs
// the latest render's closures. Listeners added with addEventListener directly
// are invisible to morph.
//
// Kept whole once key and tag match (only those fields are copied):
// canvas, video, iframe, [contenteditable], [data-opaque] (xterm hosts, the
// phone screen). input and textarea only get their attributes compared: the
// user's value, caret and IME composition live on the node and are never
// written.
//
// Reordering keeps the longest run of children already in order where they are
// and moves the rest; a child holding focus (or the pointer, below) is always
// in the kept run, since moving a node takes focus off it.
//
// Structure hold: while the primary button is down inside `parent` (and, with
// {hold: 'hover'}, while the pointer moves over it), the children up to and
// including the one under the pointer keep their order. Ones the data dropped
// stay as inert shells, new ones above it wait. Everything still updates in
// place, and when the hold ends that parent is morphed again with its last
// order. The hold applies at every level the pointer is in (a card in a group
// of cards), not only to `parent`; every pinned level keeps its own last order.
// A click therefore always lands on the row it went down on, at the place it
// went down. That holds for a list laid out from the top. A surface anchored
// at the bottom or centred (a popover above the status bar, a dialog) moves
// the pressed row when anything is added or dropped on either side, so
// {freeze: 'all'} holds its whole structure instead: no node is added, moved
// or removed anywhere under `parent` (dropped ones become shells), and
// attributes and text still update in place. The release replays the last
// `next`: a click handler that changes the structure itself must morph again.
// Returns the children of `parent`.
// The listener is bound to its element and type rather than read from `this`
// and `e.type`: it then behaves like the handler itself for any caller.
function listen(el, type, fn) {
  const on = el._on ||= {};
  if (!(type in on)) el.addEventListener(type, (e) => on[type]?.call(el, e));
  on[type] = fn;
}

const OPAQUE_TAGS = new Set(['CANVAS', 'VIDEO', 'IFRAME', 'canvas', 'video', 'iframe']);
const FIELD_TAGS = new Set(['INPUT', 'TEXTAREA', 'input', 'textarea']);
const isOpaque = (o) => OPAQUE_TAGS.has(o.tagName) || o.getAttribute('contenteditable') !== null || o.getAttribute('data-opaque') !== null;
const PRESS_LIMIT = 600; // ms, as press.js: a longer press is a hold, not a click
const DRAG_LIMIT = 5000; // a drag keeps its source row until it ends
const HOVER_IDLE = 1500; // a pointer resting this long no longer holds the order

let press = null; // { target, timer }
let hoverTarget = null;
let hoverAt = 0;
let hoverTimer = 0;
const held = new Map(); // parent -> its morph opts, for parents morphed under a hold

function armHoverTimer() {
  if (hoverTimer || !hoverTarget || !held.size) return;
  const remain = Math.max(0, Math.min(HOVER_IDLE, HOVER_IDLE - (Date.now() - hoverAt)));
  hoverTimer = setTimeout(onHoverTimer, remain);
}
function clearHoverTimer() {
  if (hoverTimer) { clearTimeout(hoverTimer); hoverTimer = 0; }
}
function onHoverTimer() {
  hoverTimer = 0;
  if (!hoverTarget || !held.size) return;
  const elapsed = Date.now() - hoverAt;
  if (elapsed >= 0 && elapsed < HOVER_IDLE) { hoverTimer = setTimeout(onHoverTimer, HOVER_IDLE - elapsed); return; }
  hoverEnd();
}

export function morph(parent, next, opts = {}) {
  const hold = opts.hold || 'press';
  const fresh = [];
  collect(next, fresh);
  const target = holdTarget(parent, hold);
  const frozen = opts.freeze === 'all' && !!target;
  const rawActive = document.activeElement;
  const active = rawActive && parent.contains(rawActive) ? rawActive : null;
  if (frozen) {
    // Frozen, nothing leaves `fresh`, so the release can morph from it again.
    if (reconcile(parent, fresh, hold, active, true, null)) {
      parent._morph = fresh;
      held.set(parent, { ...opts, hold });
      if (hold === 'hover' && hoverTarget) armHoverTimer();
    } else if (held.delete(parent)) {
      parent._morph = undefined;
      if (!held.size) clearHoverTimer();
    }
  } else {
    reconcile(parent, fresh, hold, active, false, target);
    if (held.has(parent)) {
      held.set(parent, { ...opts, hold });
      if (hold === 'hover' && hoverTarget) armHoverTimer();
    }
  }
  return Array.from(parent.childNodes);
}

function collect(kids, out) {
  for (const k of Array.isArray(kids) ? kids : [kids]) {
    if (k === null || k === undefined || k === false) continue;
    if (Array.isArray(k)) collect(k, out);
    else out.push(k instanceof Node ? k : document.createTextNode(String(k)));
  }
}

function holdTarget(parent, hold) {
  if (hold === 'none') return null;
  if (press && parent.contains(press.target)) return press.target;
  if (hold === 'hover' && hoverTarget) {
    const elapsed = Date.now() - hoverAt;
    if (elapsed >= 0 && elapsed < HOVER_IDLE) {
      if (parent.contains(hoverTarget)) return hoverTarget;
    } else {
      hoverTarget = null;
    }
  }
  return null;
}

function childContaining(parent, node) {
  for (let cur = node; cur && cur !== parent; cur = cur.parentNode) {
    if (cur.parentNode === parent) return cur;
  }
  return null;
}

const kind = (n) => (n.nodeType === 1 ? n.tagName : n.nodeName);

// Morphs the children of `parent` into `fresh`. Each container level receives
// the active pointer target only if it contains it, so the order is held at
// every level the pointer is in; returns true when any structural mutation at
// this level or a descendant was deferred until hold release. `frozen` only
// patches matched pairs, all the way down, and shells the rest.
function reconcile(parent, fresh, hold, active, frozen, target) {
  const olds = Array.from(parent.childNodes);
  const current = new Set(olds);
  const match = olds.length ? new Array(fresh.length).fill(null) : null;
  const taken = olds.length ? new Set() : null;
  let keys = null;
  let seen = null;
  for (let i = 0; i < fresh.length; i++) {
    const n = fresh[i];
    if (current.has(n)) { match[i] = n; taken.add(n); }
    const k = n._key;
    if (k === undefined) continue;
    if (!seen) { seen = new Set(); keys = new Array(fresh.length); }
    if (seen.has(k)) { console.error('morph: duplicate key', k, 'under', parent); count('morph.dupKey'); continue; }
    seen.add(k);
    keys[i] = k;
  }
  if (olds.length === 0) {
    if (frozen) return fresh.length > 0;
    for (let i = 0; i < fresh.length; i++) {
      const n = fresh[i];
      buildSubtree(n);
      count(n.parentNode === parent ? 'morph.moved' : 'morph.created');
      parent.insertBefore(n, null);
    }
    if (held.delete(parent)) {
      parent._morph = undefined;
      if (!held.size) clearHoverTimer();
    }
    return false;
  }
  const targetChild = !frozen && target ? childContaining(parent, target) : null;
  const activeChild = active ? childContaining(parent, active) : null;
  let byKey = null;
  let loose = null; // kind -> { list, head } of unkeyed old children in order
  for (let i = 0; i < olds.length; i++) {
    const o = olds[i];
    if (taken.has(o)) continue;
    if (o._key !== undefined && (!byKey || !byKey.has(o._key))) {
      if (!byKey) byKey = new Map();
      byKey.set(o._key, o);
    } else {
      if (!loose) loose = new Map();
      const k = kind(o);
      const q = loose.get(k);
      if (q) q.list.push(o); else loose.set(k, { list: [o], head: 0 });
    }
  }
  let childDeferred = false;
  for (let i = 0; i < fresh.length; i++) {
    if (match[i]) continue;
    const n = fresh[i];
    let o;
    if (keys && keys[i] !== undefined) {
      if (byKey) {
        o = byKey.get(keys[i]);
        if (o && kind(o) !== kind(n)) o = undefined;
      }
    } else if (loose) {
      const q = loose.get(kind(n));
      if (q && q.head < q.list.length) o = q.list[q.head++];
    }
    if (!o) continue;
    match[i] = o; taken.add(o);
    if (patch(o, n, o === activeChild ? active : null, hold, frozen, o === targetChild ? target : null)) childDeferred = true;
  }
  if (frozen) {
    for (let i = 0; i < olds.length; i++) if (!taken.has(olds[i])) shell(olds[i]);
    let localDeferred = olds.length !== fresh.length;
    if (!localDeferred) {
      for (let i = 0; i < fresh.length; i++) {
        if (match[i] !== olds[i]) { localDeferred = true; break; }
      }
    }
    return localDeferred || childDeferred;
  }

  const plan = new Array(fresh.length);
  for (let i = 0; i < fresh.length; i++) plan[i] = match[i] || fresh[i];
  let want = plan;
  const pin = targetChild ? olds.indexOf(targetChild) : -1;
  let localDeferred = false;
  if (pin >= 0) {
    // Held: the head keeps its order, dropped nodes in it turn into shells, and
    // new nodes the data puts above the last head node wait for the release.
    const head = olds.slice(0, pin + 1);
    const inHead = new Set(head);
    let cut = -1;
    for (let i = 0; i < plan.length; i++) { if (inHead.has(plan[i])) cut = i; }
    for (let i = 0; i < head.length; i++) if (!taken.has(head[i])) shell(head[i]);
    want = head.concat(plan.filter((n, i) => !inHead.has(n) && (match[i] || i > cut)));
    localDeferred = want.length !== plan.length || want.some((n, i) => n !== plan[i]);
  }

  let sameAll = want.length === olds.length;
  if (sameAll) {
    for (let i = 0; i < olds.length; i++) {
      if (want[i] !== olds[i]) { sameAll = false; break; }
    }
  }
  if (!sameAll) {
    const keep = new Set(want);
    for (let i = 0; i < olds.length; i++) {
      const o = olds[i];
      if (!keep.has(o)) { o.remove(); count('morph.removed'); }
    }
    let ordered = true;
    let oi = 0;
    for (let i = 0; i < want.length; i++) {
      const n = want[i];
      if (!current.has(n)) continue;
      while (oi < olds.length && olds[oi] !== n) oi++;
      if (oi >= olds.length) { ordered = false; break; }
      oi++;
    }
    let stay;
    if (ordered) {
      stay = current;
    } else {
      const forced = [];
      if (pin >= 0) forced.push(olds[pin]);
      const focused = active ? childContaining(parent, active) : null;
      if (focused) forced.push(focused);
      stay = inOrder(want, olds, forced);
    }
    let ref = null;
    for (let k = want.length - 1; k >= 0; k--) {
      const n = want[k];
      if (!stay.has(n)) {
        if (!current.has(n)) buildSubtree(n);
        count(n.parentNode === parent ? 'morph.moved' : 'morph.created');
        parent.insertBefore(n, ref);
      }
      ref = n;
    }
  }
  // Each pinned level registers itself only when it actually deferred a
  // structural change: a release replay of the top morph matches kept child
  // containers as current nodes without patching them, so every level that
  // deferred changes needs its own entry to replay its last order.
  if (localDeferred) {
    parent._morph = plan;
    held.set(parent, { hold });
    if (hold === 'hover' && hoverTarget) armHoverTimer();
  } else if (held.delete(parent)) {
    parent._morph = undefined;
    if (!held.size) clearHoverTimer();
  }
  return localDeferred || childDeferred;
}

// The current children of `want` that keep their place: the longest run that is
// already in order and contains every `forced` child (a forced child out of
// order with an earlier one is dropped from the set).
function inOrder(want, olds, forced) {
  const at = new Map();
  for (let i = 0; i < olds.length; i++) at.set(olds[i], i);
  const pos = new Map();
  for (let i = 0; i < want.length; i++) pos.set(want[i], i);
  const must = [];
  for (const f of forced) {
    if (!pos.has(f) || must.includes(f)) continue;
    if (must.every((m) => (pos.get(m) < pos.get(f)) === (at.get(m) < at.get(f)))) must.push(f);
  }
  must.sort((a, b) => pos.get(a) - pos.get(b));
  // Only nodes on the right side of every forced node can join the run; any
  // longest run of those then contains all forced nodes.
  const seq = [];
  let m = 0;
  for (let i = 0; i < want.length; i++) {
    const n = want[i];
    if (!at.has(n)) continue;
    while (m < must.length && pos.get(must[m]) < i) m++;
    const lo = m > 0 ? at.get(must[m - 1]) : -1;
    const hi = must[m] && pos.get(must[m]) > i ? at.get(must[m]) : Infinity;
    if (must[m] === n || (at.get(n) > lo && at.get(n) < hi)) seq.push(n);
  }
  // Longest increasing subsequence of old positions (patience sorting).
  const tails = [], prev = new Array(seq.length);
  for (let i = 0; i < seq.length; i++) {
    const v = at.get(seq[i]);
    let a = 0, b = tails.length;
    while (a < b) { const c = (a + b) >> 1; if (at.get(seq[tails[c]]) < v) a = c + 1; else b = c; }
    prev[i] = a > 0 ? tails[a - 1] : -1;
    tails[a] = i;
  }
  const stay = new Set();
  for (let i = tails.length ? tails[tails.length - 1] : -1; i >= 0; i = prev[i]) stay.add(seq[i]);
  return stay;
}

function patch(o, n, active, hold, frozen, target) {
  if (o.nodeType !== 1) {
    if (o.nodeValue !== n.nodeValue) { o.nodeValue = n.nodeValue; count('morph.patched'); }
    return false;
  }
  if (o._key !== undefined || n._key !== undefined) o._key = n._key;
  if (o._x !== undefined || n._x !== undefined) o._x = n._x;
  if (o._tick !== undefined || n._tick !== undefined) o._tick = n._tick;
  handlers(o, n);
  if (isOpaque(o)) return;
  const nAttrs = n.attributes;
  for (let i = 0; i < nAttrs.length; i++) {
    const a = nAttrs[i];
    if (o.getAttributeNS(a.namespaceURI, a.localName) === a.value) continue;
    o.setAttributeNS(a.namespaceURI, a.name, a.value);
    count('morph.patched');
  }
  const oAttrs = o.attributes;
  for (let i = oAttrs.length - 1; i >= 0; i--) {
    const a = oAttrs[i];
    if (n.hasAttributeNS(a.namespaceURI, a.localName)) continue;
    o.removeAttributeNS(a.namespaceURI, a.localName);
    count('morph.patched');
  }
  if (FIELD_TAGS.has(o.tagName)) return;
  const sameChildren = n._childrenSignature !== undefined && o._childrenSignature === n._childrenSignature;
  if (sameChildren) return false;
  o._childrenSignature = undefined;
  buildChildren(n);
  const oKids = o.childNodes;
  const nKids = n.childNodes;
  if (oKids.length === 0 && nKids.length === 0) {
    if (!frozen && held.delete(o)) {
      o._morph = undefined;
      if (!held.size) clearHoverTimer();
    }
    o._childrenSignature = n._childrenSignature;
    return false;
  }
  if (!held.has(o) && !target && oKids.length === 1 && nKids.length === 1) {
    const o0 = oKids[0], n0 = nKids[0];
    if (o0.nodeType === 3 && n0.nodeType === 3 && o0._key === undefined && n0._key === undefined) {
      if (o0 !== n0) patch(o0, n0, null, hold, frozen, null);
      o._childrenSignature = n._childrenSignature;
      return false;
    }
  }
  // Frozen overrides per-level pinning; otherwise each level pins around the
  // pointer target it contains itself (the wall's group/grid nesting).
  const deferred = reconcile(o, Array.from(nKids), hold, active, frozen, target);
  o._childrenSignature = deferred ? undefined : n._childrenSignature;
  return deferred;
}

function handlers(o, n) {
  if (!o._on && !n._on) return;
  const on = o._on ||= {};
  for (const t in on) if (!n._on || !(t in n._on)) on[t] = undefined;
  for (const t in n._on) listen(o, t, n._on[t]);
}

// A held child the data dropped: it stays in place until the release, but it
// can no longer be used and no handler in it runs.
function shell(o) {
  if (o.nodeType !== 1) return;
  o.setAttribute('inert', '');
  o.setAttribute('aria-hidden', 'true');
  for (const el of [o, ...o.querySelectorAll('*')]) {
    el._childrenSignature = undefined;
    if (el._on) for (const t in el._on) el._on[t] = undefined;
  }
}

// Re-morphs every held parent whose hold has ended, with its last full order.
function release() {
  for (const [parent, opts] of [...held]) {
    if (parent.isConnected === false) {
      held.delete(parent);
      parent._morph = undefined;
      continue;
    }
    if (holdTarget(parent, opts.hold)) {
      if (opts.hold === 'hover' && hoverTarget) armHoverTimer();
      continue;
    }
    held.delete(parent);
    const plan = parent._morph;
    parent._morph = undefined;
    try { morph(parent, plan, opts); } catch (e) { console.error('morph release failed', e); }
  }
  if (!held.size) clearHoverTimer();
}

function pressEnd() {
  if (!press) return;
  clearTimeout(press.timer);
  press = null;
  release();
}
function hoverEnd() {
  clearHoverTimer();
  if (!hoverTarget) return;
  hoverTarget = null;
  hoverAt = 0;
  release();
}

if (typeof document !== 'undefined' && typeof document.addEventListener === 'function') {
  // The press window is press.js's: primary button down to just after its
  // click, a cancel, a lost window focus or PRESS_LIMIT; a drag extends it.
  // "After" is a task: for a real click the browser runs microtasks between
  // listeners, so one queued here would release the hold before the target's
  // handler and the handler would act on rows the user never saw.
  document.addEventListener('pointerdown', (e) => {
    if (e.button !== 0 || press) return;
    press = { target: e.target, timer: setTimeout(pressEnd, PRESS_LIMIT) };
  }, true);
  document.addEventListener('pointercancel', pressEnd, true);
  document.addEventListener('dragstart', () => {
    if (!press) return;
    clearTimeout(press.timer);
    press.timer = setTimeout(pressEnd, DRAG_LIMIT);
  }, true);
  document.addEventListener('dragend', pressEnd, true);
  document.addEventListener('drop', pressEnd, true);
  document.addEventListener('click', () => { if (press) setTimeout(pressEnd, 0); }, true);
  // Hover: from a pointer move until the pointer leaves the page or rests.
  document.addEventListener('pointermove', (e) => {
    hoverTarget = e.target;
    hoverAt = Date.now();
    if (held.size) release();
  }, true);
  document.addEventListener('pointerout', (e) => { if (!e.relatedTarget) hoverEnd(); }, true);
  window.addEventListener('blur', () => { pressEnd(); hoverEnd(); });
}

// ---------- icons (drawn for Loom, 24x24 stroke) ----------
const P = {
  image: '<rect x="3" y="3" width="18" height="18" rx="2"/><circle cx="8" cy="8" r="1.5"/><path d="m21 15-5-5L5 21"/>',
  download: '<path d="M21 15v4a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2v-4M7 10l5 5 5-5M12 15V3"/>',
  files: '<path d="M14 3H7a2 2 0 0 0-2 2v14a2 2 0 0 0 2 2h10a2 2 0 0 0 2-2V8z"/><path d="M14 3v5h5"/>',
  listTree: '<path d="M20 6H9M20 12H13M20 18H13"/><path d="M4 6v10a2 2 0 0 0 2 2h2M4 10a2 2 0 0 0 2 2h2"/>',
  search: '<circle cx="11" cy="11" r="6.5"/><path d="m20 20-4.2-4.2"/>',
  filter: '<path d="M4 5h16l-6.2 7.4v5.3l-3.6 1.9v-7.2z"/>',
  git: '<circle cx="6" cy="6" r="2.4"/><circle cx="6" cy="18" r="2.4"/><circle cx="18" cy="8" r="2.4"/><path d="M6 8.4v7.2M18 10.4c0 4-4 4.6-9.8 6.4"/>',
  branch: '<circle cx="6" cy="5.5" r="2.2"/><circle cx="6" cy="18.5" r="2.2"/><circle cx="18" cy="7" r="2.2"/><path d="M6 7.7v8.6M18 9.2c0 4.2-5 4.6-10.4 7.6"/>',
  paperclip: '<path d="M20.5 11 11 20.5a6 6 0 0 1-8.5-8.5l10-10a4 4 0 1 1 5.7 5.7l-10 10a2 2 0 1 1-2.8-2.8l9-9"/>',
  tune: '<path d="M3 5h5m4 0h9M3 12h10m4 0h4M3 19h3m4 0h11"/><circle cx="10" cy="5" r="2"/><circle cx="15" cy="12" r="2"/><circle cx="8" cy="19" r="2"/>',
  signal: '<circle cx="12" cy="12" r="2" fill="currentColor"/><path d="M7.7 7.7a6 6 0 0 0 0 8.6m8.6-8.6a6 6 0 0 1 0 8.6M5 5a10 10 0 0 0 0 14M19 5a10 10 0 0 1 0 14"/>',
  shield: '<path d="M12 2 3.5 5.5v6Q4 18 12 22q8-4 8.5-10.5v-6Z"/><path d="M12 7v5m0 4h.01"/>',
  meter: '<path d="M3 18a10 10 0 1 1 18 0M12 14l5-6"/><circle cx="12" cy="14" r="1.5"/>',
  stopwatch: '<circle cx="12" cy="14" r="8"/><path d="M10 2h4m-2 4V2m6 5 1.5-1.5M12 14l3-3"/>',
  arrowUp: '<path d="M12 20V4m-7 7 7-7 7 7"/>',
  agents: '<rect x="4" y="7" width="16" height="12" rx="3.5"/><path d="M12 7V3.8"/><circle cx="12" cy="3.4" r=".9"/><path d="M9 12.5v1.5M15 12.5v1.5M2 12v3M22 12v3"/>',
  settings: '<circle cx="12" cy="12" r="3"/><path d="M19.4 15a1.7 1.7 0 0 0 .3 1.8l.1.1a2 2 0 1 1-2.8 2.8l-.1-.1a1.7 1.7 0 0 0-1.8-.3 1.7 1.7 0 0 0-1 1.5V21a2 2 0 1 1-4 0v-.1a1.7 1.7 0 0 0-1.1-1.5 1.7 1.7 0 0 0-1.8.3l-.1.1a2 2 0 1 1-2.8-2.8l.1-.1a1.7 1.7 0 0 0 .3-1.8 1.7 1.7 0 0 0-1.5-1H3a2 2 0 1 1 0-4h.1a1.7 1.7 0 0 0 1.5-1.1 1.7 1.7 0 0 0-.3-1.8l-.1-.1a2 2 0 1 1 2.8-2.8l.1.1a1.7 1.7 0 0 0 1.8.3H9a1.7 1.7 0 0 0 1-1.5V3a2 2 0 1 1 4 0v.1a1.7 1.7 0 0 0 1 1.5 1.7 1.7 0 0 0 1.8-.3l.1-.1a2 2 0 1 1 2.8 2.8l-.1.1a1.7 1.7 0 0 0-.3 1.8V9a1.7 1.7 0 0 0 1.5 1H21a2 2 0 1 1 0 4h-.1a1.7 1.7 0 0 0-1.5 1z"/>',
  plus: '<path d="M12 5v14M5 12h14"/>',
  x: '<path d="M6 6l12 12M18 6 6 18"/>',
  splitH: '<rect x="3.5" y="4.5" width="17" height="15" rx="2.5"/><path d="M12 4.5v15"/>',
  splitV: '<rect x="3.5" y="4.5" width="17" height="15" rx="2.5"/><path d="M3.5 12h17"/>',
  terminal: '<rect x="3" y="4.5" width="18" height="15" rx="2.5"/><path d="m7.5 9.5 3 2.5-3 2.5M12.5 15h4"/>',
  chat: '<path d="M21 11.5a8.38 8.38 0 0 1-.9 3.8 8.5 8.5 0 0 1-7.6 4.7 8.38 8.38 0 0 1-3.8-.9L3 21l1.9-5.7a8.38 8.38 0 0 1-.9-3.8 8.5 8.5 0 0 1 4.7-7.6 8.38 8.38 0 0 1 3.8-.9h.5a8.48 8.48 0 0 1 8 8v.5z"/>',
  folder: '<path d="M3.5 7.5a2 2 0 0 1 2-2h3.6l2 2h7.4a2 2 0 0 1 2 2v7.5a2 2 0 0 1-2 2h-13a2 2 0 0 1-2-2z"/>',
  folderOpen: '<path d="M3.5 17V7.5a2 2 0 0 1 2-2h3.6l2 2h6.4a2 2 0 0 1 2 2v1"/><path d="M3.5 17l2.3-5.4a1.6 1.6 0 0 1 1.5-1h12.4a1 1 0 0 1 .9 1.4L18.4 17.8a1.8 1.8 0 0 1-1.7 1.2H5.3a1.8 1.8 0 0 1-1.8-2z"/>',
  file: '<path d="M14 3H7a2 2 0 0 0-2 2v14a2 2 0 0 0 2 2h10a2 2 0 0 0 2-2V8z"/><path d="M14 3v5h5"/>',
  layers: '<path d="m2 7 10-5 10 5-10 5zM2 12l10 5 10-5M2 17l10 5 10-5"/>',
  chevron: '<path d="m9 6 6 6-6 6"/>',
  chevronDown: '<path d="m6 9 6 6 6-6"/>',
  refresh: '<path d="M20 11a8 8 0 1 0-2.3 5.7"/><path d="M20 4.5V11h-6.5"/>',
  collapse: '<path d="m7 15 5-5 5 5"/><path d="M5 20h14"/>',
  compress: '<path d="M12 21v-5.5M12 8.5V3M4 12h16M9.5 18l2.5-2.5 2.5 2.5M9.5 6l2.5 2.5L14.5 6"/>',
  newFile: '<path d="M13 3H7a2 2 0 0 0-2 2v14a2 2 0 0 0 2 2h10a2 2 0 0 0 2-2V9z"/><path d="M13 3v6h6M12 12.5v5M9.5 15h5"/>',
  newFolder: '<path d="M3.5 7.5a2 2 0 0 1 2-2h3.6l2 2h7.4a2 2 0 0 1 2 2v7.5a2 2 0 0 1-2 2h-13a2 2 0 0 1-2-2z"/><path d="M12 10.5v5M9.5 13h5"/>',
  folderPlus: '<path d="M3.5 7.5a2 2 0 0 1 2-2h3.6l2 2h7.4a2 2 0 0 1 2 2v7.5a2 2 0 0 1-2 2h-13a2 2 0 0 1-2-2z"/><path d="M12 10.5v5M9.5 13h5"/>',
  send: '<path d="M4 12 20 4l-5 16-3.5-6.5z"/><path d="m11.5 13.5 3.5-3.5"/>',
  eye: '<path d="M2.5 12S6 5.5 12 5.5 21.5 12 21.5 12 18 18.5 12 18.5 2.5 12 2.5 12z"/><circle cx="12" cy="12" r="2.8"/>',
  check: '<path d="m5 12.5 4.5 4.5L19 7.5"/>',
  circleCheck: '<circle cx="12" cy="12" r="10"/><path d="m9 12 2 2 4-4"/>',
  circleCheckFilled: '<circle cx="12" cy="12" r="9.5" fill="currentColor" stroke="none"/><path d="m8.2 12.2 2.4 2.4 5.2-5.2" stroke="var(--sidebar-row-surface, var(--card))" stroke-width="2.4"/>',
  circleCheckSoft: '<circle cx="12" cy="12" r="9.25" fill="currentColor" fill-opacity="0.12" stroke-opacity="0.62" stroke-width="1.9"/><path d="m8.3 12.2 2.4 2.4 5-5.1" stroke-width="2.2"/>',
  pause: '<path d="M8.5 6v12M15.5 6v12"/>',
  warn: '<path d="M12 4 2.8 19.5h18.4z"/><path d="M12 10v4.2M12 17.2v.1"/>',
  more: '<circle cx="5.5" cy="12" r="1"/><circle cx="12" cy="12" r="1"/><circle cx="18.5" cy="12" r="1"/>',
  diff: '<path d="M8 4v10M3 9h10M13 20h8M6 20h.01"/><rect x="14" y="4" width="7" height="10" rx="1.5"/>',
  layout: '<rect x="3.5" y="4.5" width="17" height="15" rx="2.5"/><path d="M3.5 13.5h17M10 4.5v9"/>',
  layoutLeft: '<rect x="3.5" y="4.5" width="17" height="15" rx="2.5"/><path d="M10 4.5v15"/>',
  bolt: '<path d="M13 2.5 4.5 13.5H12l-1 8 8.5-11H12z"/>',
  sparkle: '<path d="M12 3v4M12 17v4M3 12h4M17 12h4M6 6l2.5 2.5M15.5 15.5 18 18M6 18l2.5-2.5M15.5 8.5 18 6"/>',
  paste: '<path d="M9 4.5H7a2 2 0 0 0-2 2v12a2 2 0 0 0 2 2h10a2 2 0 0 0 2-2v-12a2 2 0 0 0-2-2h-2"/><rect x="9" y="3" width="6" height="3" rx="1"/><path d="M9 11h6M9 15h4"/>',
  copy: '<rect x="8" y="8" width="12" height="12" rx="2.2"/><path d="M16 8V6a2 2 0 0 0-2-2H6a2 2 0 0 0-2 2v8a2 2 0 0 0 2 2h2"/>',
  trash: '<path d="M4.5 7h15M10 11v6M14 11v6M6 7l1 12.2a2 2 0 0 0 2 1.8h6a2 2 0 0 0 2-1.8L18 7M9 7V4.5h6V7"/>',
  compose: '<path d="M12 4H6a3 3 0 0 0-3 3v11a3 3 0 0 0 3 3h11a3 3 0 0 0 3-3v-6"/><path d="m9 15 1-4 8.2-8.2a2.1 2.1 0 0 1 3 3L13 14zM16.5 4.5l3 3"/>',
  edit: '<path d="M4 20h4L19 9a2.8 2.8 0 0 0-4-4L4 16z"/>',
  back: '<path d="m15 6-6 6 6 6"/>',
  link: '<path d="M10 14a4 4 0 0 0 5.7 0l3-3A4 4 0 0 0 13 5.3l-1 1"/><path d="M14 10a4 4 0 0 0-5.7 0l-3 3A4 4 0 0 0 11 18.7l1-1"/>',
  arrowsRightLeft: '<path d="M4 8h16m-4-4 4 4-4 4M20 16H4m4-4-4 4 4 4"/>',
  dot: '<circle cx="12" cy="12" r="3.5"/>',
  question: '<path d="M9.2 9a3 3 0 1 1 4.3 2.7c-.9.5-1.5 1.2-1.5 2.3v.5"/><path d="M12 18v.1"/>',
  messageQuestion: '<path d="M2.992 16.342a2 2 0 0 1 .094 1.167l-1.065 3.29a1 1 0 0 0 1.236 1.168l3.413-.998a2 2 0 0 1 1.099.092 10 10 0 1 0-4.777-4.719"/><path d="M9.09 9a3 3 0 0 1 5.83 1c0 2-3 3-3 3"/><path d="M12 17h.01"/>',
  bell: '<path d="M6 16V11a6 6 0 0 1 12 0v5l1.5 2h-15z"/><path d="M10 20.5a2 2 0 0 0 4 0"/>',
  clock: '<circle cx="12" cy="12" r="8.5"/><path d="M12 7.5V12l3 2"/>',
  lock: '<rect x="5" y="10.5" width="14" height="9.5" rx="2"/><path d="M8.5 10.5V8a3.5 3.5 0 0 1 7 0v2.5"/>',
  code: '<path d="m8.5 7.5-5 4.5 5 4.5M15.5 7.5l5 4.5-5 4.5"/>',
  sidebarRight: '<rect x="3.5" y="4.5" width="17" height="15" rx="2.5"/><path d="M14.5 4.5v15"/>',
  panelRightClose: '<rect x="3.5" y="4.5" width="17" height="15" rx="2.5"/><path d="M14.5 4.5v15"/><path d="m8 9.5 3 2.5-3 2.5"/>',
  sidebarLeft: '<rect x="3.5" y="4.5" width="17" height="15" rx="2.5"/><path d="M9.5 4.5v15"/>',
  maximize: '<path d="M8.5 3.5h-5v5M15.5 3.5h5v5M8.5 20.5h-5v-5M15.5 20.5h5v-5"/>',
  restore: '<path d="M3.5 8.5h5v-5M20.5 8.5h-5v-5M3.5 15.5h5v5M20.5 15.5h-5v5"/>',
  pin: '<path d="M9 4h6l-1 5 3 3v2H7v-2l3-3z"/><path d="M12 14v6"/>',
  task: '<rect x="4" y="4" width="16" height="16" rx="3"/><path d="m8.5 12 2.5 2.5 4.5-5"/>',
  repo: '<path d="M6 4.5h10.5a1.5 1.5 0 0 1 1.5 1.5v13.5H7.5A1.5 1.5 0 0 1 6 18z"/><path d="M6 16.5h12M9 8h5"/>',
  worktree: '<circle cx="7" cy="6" r="2.2"/><circle cx="7" cy="18" r="2.2"/><circle cx="17" cy="12" r="2.2"/><path d="M7 8.2v7.6M9 7c4 .5 6 2 6.5 3"/>',
  pick: '<path d="M10 4H5.5A1.5 1.5 0 0 0 4 5.5V10M4 14v4.5A1.5 1.5 0 0 0 5.5 20H10M14 4h4.5A1.5 1.5 0 0 1 20 5.5V10"/><path d="m13 13 7.5 2.8-3.2 1.5-1.5 3.2z"/>',
  open: '<path d="M14 4h6v6M20 4l-8.5 8.5"/><path d="M18 14v4.5a1.5 1.5 0 0 1-1.5 1.5h-11A1.5 1.5 0 0 1 4 18.5v-11A1.5 1.5 0 0 1 5.5 6H10"/>',
  phone: '<rect x="7" y="2.5" width="10" height="19" rx="2.5"/><path d="M10.5 5.5h3M11 18.5h2"/>',
  home: '<path d="M4 10.5 12 4l8 6.5"/><path d="M6.5 9.5V20h11V9.5"/>',
  outline: '<path d="M9 6h11M9 12h8M9 18h11M4 6h.4M4 12h.4M4 18h.4"/>',
  quote: '<path d="M5 12h5V5H4v7c0 3 0 5 4 7M15 12h5V5h-6v7c0 3 0 5 4 7"/>',
  recents: '<rect x="4.5" y="4.5" width="15" height="15" rx="2"/><path d="M9 4.5v15"/>',
  chart: '<path d="M4 20V10M10 20V4M16 20v-7M22 20H2"/>',
  server: '<rect x="3.5" y="4" width="17" height="6.5" rx="2"/><rect x="3.5" y="13.5" width="17" height="6.5" rx="2"/><path d="M7 7.2h.01M7 16.8h.01"/>',
  stop: '<rect x="6.5" y="6.5" width="11" height="11" rx="2"/>',
  keyboard: '<rect x="2.5" y="6" width="19" height="12.5" rx="2.5"/><path d="M6 10h.01M10 10h.01M14 10h.01M18 10h.01M6 14h.01M18 14h.01M9 14h6"/>',
};
const iconTemplates = new Map();
function svgIcon(signature, paths, cls) {
  let template = iconTemplates.get(signature);
  if (!template) {
    template = document.createElementNS('http://www.w3.org/2000/svg', 'svg');
    template.setAttribute('viewBox', '0 0 24 24');
    template.setAttribute('aria-hidden', 'true');
    template.innerHTML = paths;
    if (template.cloneNode) iconTemplates.set(signature, template);
  }
  const svg = template.cloneNode ? template.cloneNode(true) : template;
  svg.setAttribute('class', cls);
  svg._childrenSignature = signature;
  return svg;
}

export function icon(name, cls = '') {
  const key = Object.hasOwn(P, name) ? name : 'dot';
  return svgIcon('icon:' + key, P[key], 'i ' + cls);
}

const LABELS = {
  claude: 'Claude Code', codex: 'Codex', gemini: 'Gemini CLI', opencode: 'OpenCode',
  'cursor-agent': 'Cursor CLI', amp: 'Amp', qwen: 'Qwen Code', copilot: 'GitHub Copilot CLI',
  kimi: 'Kimi', crush: 'Crush', goose: 'Goose', aider: 'Aider', droid: 'Droid',
  'kiro-cli': 'Kiro CLI', agy: 'Antigravity',
};
export const cliLabel = (name) => LABELS[name] || name;
export function cliLogo(name, engine = '') {
  const brand = cliIcon(name) || cliIcon(engine);
  if (!brand) return icon('terminal', 'logo');
  const svg = svgIcon('brand:' + brand, CLI_BRAND_PATHS[brand], 'logo cli-brand');
  svg.dataset.cli = brand;
  return svg;
}

// The URL a shipped file is requested at. loomd serves /js, /css and /vendor
// only at "<path>?v=<content hash>" and lists them in the import map of
// index.html; modules keep plain paths in `import`, which the map resolves,
// and the stylesheets and icons scripts add go through here. Without an import
// map (the dev mocks serve the files as they are) the path itself is the URL.
let assetUrls;
export function asset(path) {
  if (!assetUrls) {
    const map = typeof document === 'undefined' ? null : document.querySelector?.('script[type="importmap"]');
    assetUrls = map ? JSON.parse(map.textContent).imports : {};
  }
  return assetUrls[path] || path;
}

// Idempotently attach a lazy-loaded stylesheet to <head>. Callers pass
// asset('/css/...') so static checks see every shipped stylesheet wrapped.
export function ensureStylesheet(id, href) {
  if (typeof document === 'undefined' || !document.head) return null;
  const existing = document.querySelector?.(`link[data-loom="${id}"]`);
  if (existing) {
    if (existing.dataset?.failed === 'true') existing.remove?.();
    else return existing;
  }
  const link = h('link', { rel: 'stylesheet', href, dataset: { loom: id } });
  if (typeof link?.addEventListener === 'function') {
    const onLoad = () => {
      if (link.dataset) link.dataset.loaded = 'true';
      link.removeEventListener?.('error', onError);
    };
    const onError = () => {
      if (link.dataset) link.dataset.failed = 'true';
      link.removeEventListener?.('load', onLoad);
      link.remove?.();
    };
    link.addEventListener('load', onLoad, { once: true });
    link.addEventListener('error', onError, { once: true });
  }
  document.head.append(link);
  return link;
}

// ---------- paths ----------
export const basename = (p) => String(p ?? '').replace(/\/+$/, '').split('/').pop();

// Two worktrees for the same task often share a final directory name.
// Prefer the repository label and qualify collisions with just enough path.
export function fileRootLabels(paths, roots = []) {
  if (paths.length < 2) return new Map(paths.map(path => [path, basename(path) || path]));
  const byPath = new Map(roots.map(r => [r.path, r]));
  const labels = new Map();
  for (const path of paths) {
    const root = byPath.get(path);
    const suffix = root?.worktree && ' · ' + root.worktree;
    const name = suffix && root.name?.endsWith(suffix) ? root.name.slice(0, -suffix.length) : '';
    labels.set(path, name || basename(path) || path);
  }
  for (let depth = 2;; depth++) {
    const seen = new Set(), clashes = new Set();
    for (const name of labels.values()) {
      if (seen.has(name)) clashes.add(name);
      seen.add(name);
    }
    if (!clashes.size) return labels;
    for (const [path, name] of labels) {
      if (clashes.has(name)) labels.set(path, path.split('/').slice(-depth).join('/'));
    }
  }
}
export const dirname = (p) => { const s = p.replace(/\/+$/, ''); const i = s.lastIndexOf('/'); return i <= 0 ? '/' : s.slice(0, i); };
export const within = (p, root) => p === root || p.startsWith(root.endsWith('/') ? root : root + '/');
export function relPath(p, base) {
  if (!base) return p;
  if (p === base) return '.';
  return within(p, base) ? p.slice(base.replace(/\/+$/, '').length + 1) : p;
}
export function joinPath(base, rel) {
  if (rel.startsWith('/')) return normalize(rel);
  return normalize(base.replace(/\/+$/, '') + '/' + rel);
}
export function normalize(p) {
  const out = [];
  for (const seg of p.split('/')) {
    if (!seg || seg === '.') continue;
    if (seg === '..') out.pop(); else out.push(seg);
  }
  return '/' + out.join('/');
}

// ---------- time text (pure part in time-text.js, FT44-02) ----------
// timeTag is a <time> whose datetime and title carry the full time. kind
// 'when' reads like whenText, 'rel' like relText, 'wait' like waitText with
// 「隔夜」 in front after eight hours. One minute timer (and coming back to
// the page) rewrites every such element whose text changed, so 「18:40」
// becomes 「昨天 18:40」 after midnight without a re-render.
export function timeTag(at, { cls = '', kind = 'when', seconds = false } = {}) {
  const d = at ? new Date(at) : null;
  if (!d || Number.isNaN(d.getTime())) return null;
  const el = h('time' + cls, { datetime: d.toISOString(), dataset: seconds ? { when: kind, seconds: '1' } : { when: kind } });
  paintTime(el, new Date());
  watchTimes();
  return el;
}
// setTime points an existing <time> (made by timeTag or by hand) at another
// instant, or clears it.
export function setTime(el, at, kind = 'when') {
  const d = at ? new Date(at) : null;
  if (!d || Number.isNaN(d.getTime())) { el.removeAttribute('datetime'); delete el.dataset.when; el.textContent = ''; el.title = ''; return; }
  el.dateTime = d.toISOString();
  el.dataset.when = kind;
  paintTime(el, new Date());
  watchTimes();
}
function paintTime(el, now) {
  const at = new Date(el.dateTime);
  const kind = el.dataset.when;
  const text = kind === 'rel' ? relText(at, now)
    : kind === 'wait' ? (overnight(at, now) ? '隔夜 · ' : '') + waitText(at, now)
      : whenText(at, now, { seconds: el.dataset.seconds === '1' });
  if (el.textContent !== text) el.textContent = text;
  const title = fullText(at);
  if (el.title !== title) el.title = title;
  if (kind === 'wait') el.classList.toggle('overnight', overnight(at, now));
}
// paintTimes rewrites every timeTag now (the minute timer, coming back to the
// page, a new user zone).
export function paintTimes() {
  if (typeof document === 'undefined') return;
  const now = new Date();
  for (const el of document.querySelectorAll('time[data-when]')) paintTime(el, now);
}
let timesWatched = false;
function watchTimes() {
  if (timesWatched) return;
  timesWatched = true;
  setInterval(() => { if (!document.hidden) paintTimes(); }, 60000);
  document.addEventListener('visibilitychange', () => { if (!document.hidden) paintTimes(); });
}

// ---------- fuzzy match (pure part in fuzzy.js) ----------
export { fuzzy } from './fuzzy.js';
export function highlight(text, pos, offset = 0) {
  const frag = document.createDocumentFragment();
  if (!pos?.length || !text) { if (text) frag.append(text); return frag; }
  const set = new Set();
  for (let i = 0; i < pos.length; i++) {
    const p = pos[i] - offset;
    if (p >= 0 && p < text.length) set.add(p);
  }
  if (!set.size) { frag.append(text); return frag; }
  let buf = '', bold = '';
  for (let i = 0; i < text.length; i++) {
    if (set.has(i)) {
      if (buf) { frag.append(buf); buf = ''; }
      bold += text[i];
    } else {
      if (bold) { frag.append(h('b', bold)); bold = ''; }
      buf += text[i];
    }
  }
  if (bold) frag.append(h('b', bold));
  if (buf) frag.append(buf);
  return frag;
}

// ---------- storage ----------
// A value that cannot be read is not the default: the page runs with `dflt`
// but the stored text stays as it is (read-only) until the user backs it up
// (D68). Mirrored user keys also go to the Mac shell (page-state.js), which
// fills a fresh origin before the first read.
const unreadable = new Map(); // key -> 'read' | 'parse' | 'shape' | 'newer'
let pageStateReady = false;
const ready = () => { if (!pageStateReady) { pageStateReady = true; hydratePageState(); } };
const markUnreadable = (key, why) => {
  if (unreadable.has(key)) return;
  unreadable.set(key, why);
  bus.emit('store-unreadable', { key, why });
};
export const BACKUP_PREFIX = 'loom.unreadable.';
export const store = {
  get(key, dflt) {
    ready();
    let v;
    try { v = localStorage.getItem(key); } catch { markUnreadable(key, 'read'); return dflt; }
    if (v === null) return dflt;
    try { return JSON.parse(v); } catch { markUnreadable(key, 'parse'); return dflt; }
  },
  // The stored value for a read-modify-write, without deciding whether this
  // page may use it: invalid text yields `dflt` and is not marked unreadable
  // (the write itself is what `set` refuses, until a backup unlocks it).
  peek(key, dflt) {
    ready();
    let v;
    try { v = localStorage.getItem(key); } catch { return dflt; }
    if (v === null) return dflt;
    try { return JSON.parse(v); } catch { return dflt; }
  },
  set(key, val) {
    ready();
    if (unreadable.has(key)) return false;
    let text;
    try { text = JSON.stringify(val); localStorage.setItem(key, text); } catch { return false; }
    mirrorWrite(key, text);
    return true;
  },
  remove(key) {
    ready();
    if (unreadable.has(key)) return false;
    try { localStorage.removeItem(key); } catch { return false; }
    mirrorWrite(key, null);
    return true;
  },
  // The caller parsed the value but cannot use it: 'shape' (not what it
  // stores there) or 'newer' (a newer schema than this page knows).
  reject(key, why = 'shape') { markUnreadable(key, why); },
  unreadable: (key) => unreadable.has(key),
  unreadableWhy: (key) => unreadable.get(key) || null,
  unreadableKeys: () => [...unreadable.keys()],
  // Copy the original text to `loom.unreadable.<key>`; only then may the key
  // be written again. False keeps it read-only.
  backup(key) {
    if (!unreadable.has(key)) return true;
    try {
      const raw = localStorage.getItem(key);
      if (raw !== null) localStorage.setItem(BACKUP_PREFIX + key, raw);
    } catch { return false; }
    unreadable.delete(key);
    return true;
  },
};

// ---------- events ----------
export class Emitter {
  constructor(label = '') { this.m = new Map(); this.label = label; }
  on(ev, fn) { if (!this.m.has(ev)) this.m.set(ev, new Set()); this.m.get(ev).add(fn); return () => this.m.get(ev).delete(fn); }
  emit(ev, ...a) {
    if (this.label) count(`${this.label}.${ev}`);
    for (const fn of this.m.get(ev) || []) { try { fn(...a); } catch (e) { console.warn(e); } }
  }
}
export const bus = new Emitter('event');

// Scroll only `box` (never its overflow:hidden ancestors) so `el` is visible.
export function scrollIntoStrip(box, el) {
  if (!box || !el) return;
  const l = el.offsetLeft - box.offsetLeft, r = l + el.offsetWidth;
  if (l < box.scrollLeft) box.scrollLeft = l;
  else if (r > box.scrollLeft + box.clientWidth) box.scrollLeft = r - box.clientWidth;
}
export const debounce = (fn, ms) => {
  let t;
  const call = (...a) => {
    clearTimeout(t);
    t = setTimeout(() => { t = undefined; fn(...a); }, ms);
  };
  call.cancel = () => { clearTimeout(t); t = undefined; };
  return call;
};
// fn that a burst of calls turns into one run, `ms` after the first call. For
// the redraw an event asks for: every Agent/terminal change emits events whose
// listeners rebuild whole views, and a burst must rebuild each view once.
export const soon = (fn, ms = 16) => { let t = 0; return () => { if (!t) t = setTimeout(() => { t = 0; fn(); }, ms); }; };
