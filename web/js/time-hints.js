// FT91-01: zoned ISO times shown in the user's zone on hover. The zone is
// usertz's effective one (GET /api/timezone); until the first answer, and
// between refreshes, the last known value (at first the page's own zone).
import { h } from './util.js';
import { api } from './api.js';
import { pageZone } from './tz.js';
import { findZonedTimes, zoneOffset, zonedHint } from './zoned-time.js';

const ZONE_TTL = 60000;
let zone = pageZone(), zoneAt = 0, zoneAsk = null;

// userZone is the zone to read times in; a stale value asks loomd again in
// the background, never holding up the hover.
export function userZone() {
  if (Date.now() - zoneAt > ZONE_TTL && !zoneAsk) {
    zoneAsk = api.timezone().then((info) => { if (info?.timezone) zone = info.timezone; zoneAt = Date.now(); },
      () => { zoneAt = Date.now(); }).finally(() => { zoneAsk = null; });
  }
  return zone;
}

// hintedTimes is findZonedTimes without the times already in the user's zone.
export function hintedTimes(text) {
  const z = userZone();
  if (!z) return [];
  return findZonedTimes(text).filter((t) => {
    const off = zoneOffset(z, t.ms);
    return off !== null && off !== t.offset;
  });
}

export const timeHint = (t) => zonedHint(t, userZone());

// timeNodes splits text into Text nodes and dotted-underline spans: the text
// itself is unchanged, so a copy copies the original; the hint is worked out
// when the pointer arrives ("3 小时后" stays current).
export function timeNodes(text) {
  const out = [];
  let at = 0;
  for (const t of hintedTimes(text)) {
    if (t.start > at) out.push(document.createTextNode(text.slice(at, t.start)));
    out.push(h('span.zoned-time', { onmouseenter: (e) => { e.currentTarget.title = timeHint(t); } }, t.text));
    at = t.end;
  }
  if (at < text.length || !out.length) out.push(document.createTextNode(text.slice(at)));
  return out;
}
