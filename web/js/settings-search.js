// Settings search (FT52-01). The settings page's own DOM is the index, so a
// setting a feature module renders is found without registering it anywhere:
//   - every `.set-row`: its title (the label's own text), the <small> notes
//     under it and an optional `data-keywords`;
//   - every `.set-group` with its own <h3>: the heading plus the group's
//     other text (rows and nested groups are items of their own);
//   - every labelled choice outside a row (`role=radiogroup|group` with
//     aria-label, e.g. 代理模式): the label plus its options' text;
//   - every category: its tab label and page heading.
// Each item gets a stable `data-setting` key (kind:category:title) that the
// command palette uses to reveal it after the page was rebuilt.
//
// Words are case-insensitive substrings and all of them must hit (中文
// 子串, no subsequence: 「续跑」 must not match 「继续……跑」).

export const queryWords = (q) => String(q || '').toLowerCase().split(/\s+/).filter(Boolean);
export const matchesAll = (words, ...texts) => {
  const hay = texts.join('\n').toLowerCase();
  return words.every((w) => hay.includes(w));
};

// [start, end) ranges of every word in text, merged; [] when lower-casing
// changes the length (the ranges would point at the wrong characters).
export function hitRanges(text, words) {
  const t = String(text).toLowerCase();
  if (t.length !== text.length) return [];
  const rs = [];
  for (const w of words) for (let i = t.indexOf(w); i >= 0; i = t.indexOf(w, i + w.length)) rs.push([i, i + w.length]);
  rs.sort((a, b) => a[0] - b[0]);
  const out = [];
  for (const r of rs) {
    const last = out[out.length - 1];
    if (last && r[0] <= last[1]) last[1] = Math.max(last[1], r[1]);
    else out.push([...r]);
  }
  return out;
}

const MARK = 'set-hit';
const SKIP_TEXT = 'select, option, textarea, script, style';
// Text nodes under root that belong to it: not inside `skip` subtrees.
function textNodes(root, skip) {
  const out = [];
  const walk = (el) => {
    for (const n of el.childNodes) {
      if (n.nodeType === 3) { if (n.data.trim()) out.push(n); }
      else if (n.nodeType === 1 && !n.matches(SKIP_TEXT) && !skip?.(n)) walk(n);
    }
  };
  walk(root);
  return out;
}
const ownHeading = (g) => [...g.querySelectorAll('h3')].find((x) => x.closest('.set-group') === g) || null;
// Hidden by its own module (not by the inactive panel above `box`).
function hiddenIn(el, box) {
  for (let p = el; p && p !== box; p = p.parentElement) if (p.hidden) return true;
  return false;
}

// cats: [{id, label, box, tab}] in page order. Hidden tabs and items their
// module hid are left out.
export function settingItems(cats) {
  const out = [];
  for (const c of cats) {
    if (c.tab?.hidden) continue;
    const seen = new Map();
    const add = (kind, el, title, desc, roots) => {
      title = title.replace(/\s+/g, ' ').trim();
      if (!title || hiddenIn(el, c.box)) return;
      let key = `${kind}:${c.id}:${title}`;
      const n = (seen.get(key) || 0) + 1;
      seen.set(key, n);
      if (n > 1) key += '#' + n;
      if (!el.dataset.setting) el.dataset.setting = key;
      out.push({ kind, key: el.dataset.setting, cat: c.id, catLabel: c.label, el, title, desc: desc.replace(/\s+/g, ' ').trim(), keywords: el.dataset.keywords || '', roots });
    };
    const h2 = c.box.querySelector('.settings-h');
    add('cat', c.box, c.label, h2?.textContent || '', h2 ? [h2] : []);
    for (const g of c.box.querySelectorAll('.set-group')) {
      const h3 = ownHeading(g);
      if (!h3) continue;
      const skip = (n) => n === h3 || n.classList.contains('set-row') || n.classList.contains('set-group');
      add('group', g, h3.textContent, textNodes(g, skip).map((t) => t.data).join(' '), [h3, g]);
    }
    for (const el of c.box.querySelectorAll('[role="radiogroup"][aria-label], [role="group"][aria-label]')) {
      if (!el.closest('.set-row')) add('choice', el, el.getAttribute('aria-label'), textNodes(el).map((t) => t.data).join(' '), [el]);
    }
    for (const row of c.box.querySelectorAll('.set-row')) {
      const lbl = row.querySelector('.lbl') || row;
      // The label's own text (a search may have split it with marks).
      const own = [...lbl.childNodes].filter((n) => n.nodeType === 3 || n.matches?.('mark.' + MARK)).map((n) => n.textContent).join('');
      const title = own.trim() ? own : (lbl.firstElementChild?.textContent || '');
      add('row', row, title, [...lbl.querySelectorAll('small')].map((s) => s.textContent).join(' '), [lbl]);
    }
  }
  return out;
}

function unmark(root) {
  const parents = new Set();
  for (const m of root.querySelectorAll('mark.' + MARK)) {
    const parent = m.parentNode;
    m.replaceWith(document.createTextNode(m.textContent));
    if (parent) parents.add(parent);
  }
  for (const parent of parents) parent.normalize();
}
function mark(item, words) {
  // A group's own text: rows and nested groups mark themselves.
  const done = (n) => n.matches('mark.' + MARK);
  const own = (n) => done(n) || n.classList.contains('set-row') || n.classList.contains('set-group');
  for (const root of item.roots) {
    for (const t of textNodes(root, item.kind === 'group' && root === item.el ? own : done)) {
      const rs = hitRanges(t.data, words);
      if (!rs.length) continue;
      const frag = document.createDocumentFragment();
      let at = 0;
      for (const [a, b] of rs) {
        if (a > at) frag.append(t.data.slice(at, a));
        const m = document.createElement('mark');
        m.className = MARK;
        m.textContent = t.data.slice(a, b);
        frag.append(m);
        at = b;
      }
      if (at < t.data.length) frag.append(t.data.slice(at));
      t.replaceWith(frag);
    }
  }
}

// Inside a category that did not hit as a whole, keep the hit items, the
// way down to them and the headings of the groups on that way; hide every
// other sibling along it.
function prune(box, hits) {
  const shown = new Set(hits.map((i) => i.el));
  const h2 = box.querySelector('.settings-h');
  if (h2) shown.add(h2);
  const path = new Set();
  const up = (el) => { for (let p = el.parentElement; p && p !== box && !path.has(p); p = p.parentElement) path.add(p); };
  for (const el of [...shown]) up(el);
  for (const p of [...path]) {
    if (!p.classList.contains('set-group')) continue;
    const h3 = ownHeading(p);
    if (h3 && !shown.has(h3)) { shown.add(h3); up(h3); }
  }
  const walk = (el) => {
    for (const child of el.children) {
      if (shown.has(child)) continue;
      if (path.has(child)) walk(child);
      else child.classList.add('set-miss');
    }
  };
  walk(box);
}

// The page's search: filters while the query is not empty and keeps
// filtering rows that modules render later (async loads, re-renders).
// page: {cats(), content, show(id), active()}; status: a role=status node.
export function createSettingsSearch(page, status) {
  let words = [];
  const observer = new MutationObserver(() => apply(false));
  function reset() {
    unmark(page.content);
    for (const el of page.content.querySelectorAll('.set-miss')) el.classList.remove('set-miss');
    for (const c of page.cats()) { c.tab.classList.remove('set-none'); c.tab.querySelector('.set-count')?.remove(); }
  }
  // follow: the query changed, so open the category the query names, else
  // the first one with hits, when the current one has none. A late render
  // never moves the user.
  function apply(follow) {
    observer.disconnect();
    reset();
    page.content.classList.toggle('set-searching', words.length > 0);
    page.content.classList.remove('set-nohit');
    if (!words.length) { status.textContent = ''; status.className = 'set-search-status'; return; }
    const cats = page.cats();
    const items = settingItems(cats);
    const byCat = new Map();
    for (const it of items) {
      let list = byCat.get(it.cat);
      if (!list) { list = []; byCat.set(it.cat, list); }
      list.push(it);
    }
    let total = 0, first = null, named = null, section = null;
    const counts = new Map();
    for (const c of cats) {
      if (c.tab.hidden) continue;
      const mine = byCat.get(c.id) || [];
      const hits = mine.filter((it) => matchesAll(words, it.title, it.desc, it.keywords));
      const whole = hits.some((it) => it.kind === 'cat');
      const n = whole ? Math.max(1, mine.filter((it) => it.kind !== 'cat').length) : hits.length;
      counts.set(c.id, n);
      total += n;
      if (n && !first) first = c.id;
      if (whole && !named) named = c.id;
      if (!section && hits.some((it) => it.kind === 'group' && matchesAll(words, it.title))) section = c.id;
      if (!whole) prune(c.box, hits);
      for (const it of whole ? mine : hits) mark(it, words);
      c.tab.classList.toggle('set-none', !n);
      if (!n) continue;
      const badge = document.createElement('span');
      badge.className = 'set-count';
      badge.textContent = String(n);
      const sr = document.createElement('span');
      sr.className = 'sr-only';
      sr.textContent = ' 项匹配';
      badge.append(sr);
      c.tab.append(badge);
    }
    if (!total) {
      page.content.classList.add('set-nohit');
      status.className = 'set-search-status empty';
      status.textContent = '没有找到，试试『通知』『Agent』';
    } else {
      status.className = 'set-search-status sr-only';
      status.textContent = `找到 ${total} 项设置`;
      // Prefer the requested category or setting group over an incidental
      // match in e.g. a keyboard shortcut's description.
      if (follow) {
        const target = named || section || (counts.get(page.active()) ? page.active() : first);
        if (target && target !== page.active()) page.show(target);
      }
    }
    observer.takeRecords();
    observer.observe(page.content, { childList: true, subtree: true, characterData: true });
  }
  return {
    set(q) { words = queryWords(q); apply(true); },
    words: () => words,
    // The first control left in the shown category, for Enter.
    firstControl() {
      const panel = page.content.querySelector('.settings-panel:not([hidden])');
      return panel ? firstControl(panel) : null;
    },
    dispose() { observer.disconnect(); },
  };
}
const CONTROL = '[role="switch"], input, select, textarea, button, [tabindex="0"]';
// The first control in el that is shown (the search hides misses).
export const firstControl = (el) => [...el.querySelectorAll(CONTROL)].find((c) => c.getClientRects().length) || null;
