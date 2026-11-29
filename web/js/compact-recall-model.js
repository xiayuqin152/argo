// Pure rules of 「刚压缩过（第 N 次）· 回顾我的要求」 (FT36-01, FT48-03): after
// a compaction the pane head offers the user's own earlier words, to be sent
// again as one reference chip. No DOM access, so it runs under `node --test`.

export const RECALL_MAX = 20; // own words listed, newest first
export const PIN_RUNS = 200;  // runs whose pins are kept

// compactionsGrown reports the runs whose Usage.Compactions is larger than
// the page last saw (FT48-03: the same rule for Claude and Codex, no
// PostCompact hook needed). The first sight of a run is its baseline, so a
// page opened after a compaction says nothing; a smaller count (a resumed
// run counting again) only moves the baseline. seen: Map run → count,
// updated in place. → [{run, n}]
export function compactionsGrown(seen, cards) {
  const out = [];
  for (const c of Array.isArray(cards) ? cards : []) {
    const n = c?.usage?.compactions;
    if (!c?.run || !Number.isInteger(n)) continue;
    const before = seen.get(c.run);
    seen.set(c.run, n);
    if (before !== undefined && n > before) out.push({ run: c.run, n });
  }
  return out;
}

// recallItems lists what the user said, newest first: an Agent's own user
// turns (Argo's automatic 「继续」 and empty ones left out), or for a Leader
// its ledger items still open or doing (falling back to the turns when the
// ledger is not there). Pinned keys come checked. → [{key, text, at, checked}]
export function recallItems({ turns = [], ledger = null, leader = false, pins = new Set() } = {}) {
  const list = leader && ledger
    ? (ledger.items || []).filter((it) => it.status === 'open' || it.status === 'doing')
      .map((it) => ({ key: 'ledger:' + it.id, text: String(it.text || it.summary || ''), at: it.created || '' }))
    : (Array.isArray(turns) ? turns : []).filter((t) => t?.by !== 'argo' && String(t?.text || '').trim())
      .map((t) => ({ key: 'turn:' + t.nativeId, text: String(t.text), at: t.at || '' }));
  return list.reverse().slice(0, RECALL_MAX).map((it) => ({ ...it, checked: pins.has(it.key) }));
}

// chosenTexts are the ticked items in the order they were said.
export const chosenTexts = (items, checked) => items.filter((i) => checked.has(i.key)).reverse().map((i) => i.text);

// Pins: per run, the item keys the user pinned, kept in localStorage under
// the host's key. → Map run → Set(key)
export function loadPins(storage, key) {
  if (!key) return new Map();
  try {
    const v = JSON.parse(storage?.getItem(key) || '{}');
    return new Map(Object.entries(v && typeof v === 'object' ? v : {})
      .filter(([, keys]) => Array.isArray(keys)).map(([run, keys]) => [run, new Set(keys.filter((k) => typeof k === 'string'))]));
  } catch { return new Map(); }
}
export function setPin(pins, storage, key, run, item, on) {
  const set = pins.get(run) || new Set();
  if (on) set.add(item); else set.delete(item);
  pins.delete(run); // the newest run last
  if (set.size) pins.set(run, set);
  while (pins.size > PIN_RUNS) pins.delete(pins.keys().next().value);
  if (key) try { storage?.setItem(key, JSON.stringify(Object.fromEntries([...pins].map(([r, s]) => [r, [...s]])))); } catch { /* storage full or off: kept for this page */ }
}

export const recallHint = (n) => `刚压缩过（第 ${n} 次）· 回顾我的要求`;
