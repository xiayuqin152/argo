// Agent operations on the user's Mac and phone, from GET /api/mac/events
// (PM-03). loomd sends one {type:"macActivity", id, run, op} when an Agent's
// call starts and the same id with done:true when it ends; a page that
// connects meanwhile gets the running ones right after {type:"host"}. The
// Mac's own echo of a call has no id and is not counted. Calls without a run
// (the user's own `loomd mac`, loomd's device probe) belong to no Agent row.

// Keep the indicator across the Agent's thinking time, then end it after a
// quiet period. This is display state only; it grants no device control.
export const LINGER_MS = 30_000;

export class MacActivity {
  constructor() {
    this.open = new Map();   // id → { run, phone }
    this.recent = new Map(); // run → { macUntil, phoneUntil }, independent holds
  }

  // apply returns whether the busy state changed.
  apply(m, now = Date.now()) {
    if (!m || m.type !== 'macActivity' || !Number.isSafeInteger(m.id) || m.id <= 0) return false;
    if (m.done === true) {
      const a = this.open.get(m.id);
      if (!a) return false;
      this.open.delete(m.id);
      const r = this.recent.get(a.run) || { macUntil: 0, phoneUntil: 0 };
      r[a.phone ? 'phoneUntil' : 'macUntil'] = now + LINGER_MS;
      this.recent.set(a.run, r);
      return true;
    }
    if (typeof m.run !== 'string' || !m.run || this.open.has(m.id)) return false;
    this.open.set(m.id, { run: m.run, phone: typeof m.op === 'string' && m.op.startsWith('phone.') });
    return true;
  }

  // reset forgets everything (the socket is gone; the next one resends what runs).
  reset() {
    const had = this.open.size > 0 || this.recent.size > 0;
    this.open.clear();
    this.recent.clear();
    return had;
  }

  // busy says what run is using right now (or just finished using), or null.
  busy(run, now = Date.now()) {
    let mac = false, phone = false;
    for (const a of this.open.values()) {
      if (a.run !== run) continue;
      if (a.phone) phone = true; else mac = true;
    }
    const r = this.recent.get(run);
    if (r) { mac ||= r.macUntil > now; phone ||= r.phoneUntil > now; }
    return mac || phone ? { mac, phone } : null;
  }

  runs(now = Date.now()) {
    const out = new Set([...this.open.values()].map((a) => a.run));
    for (const [run, r] of this.recent) if (r.macUntil > now || r.phoneUntil > now) out.add(run);
    return out;
  }

  // nextExpiry is when a lingering badge goes away (ms epoch), or 0; expired
  // entries are dropped.
  nextExpiry(now = Date.now()) {
    let next = 0;
    for (const [run, r] of this.recent) {
      if (r.macUntil <= now && r.phoneUntil <= now) { this.recent.delete(run); continue; }
      for (const until of [r.macUntil, r.phoneUntil]) if (until > now && (!next || until < next)) next = until;
    }
    return next;
  }
}

// badgeText is the badge and its spoken label.
export function badgeText(b) {
  if (b.mac && b.phone) return { text: 'Mac·手机', label: '正在用 Mac 和手机' };
  if (b.phone) return { text: '手机', label: '正在用手机' };
  return { text: 'Mac', label: '正在用 Mac' };
}
