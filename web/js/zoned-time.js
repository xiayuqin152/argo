// FT91-01: ISO 8601 times that name their zone, read in the user's zone.
// Only an explicit zone counts — Z, ±HH:MM, ±HHMM, or a following UTC/GMT —
// so a zoneless time or a Unix second is never guessed at. Agents also drop
// the year ("11-03T17:45:00Z"); with the T it is read as the nearest such
// date. Only ASCII letters and digits bound a time: Chinese text runs into it
// (「于2026-11-03T17:45:00Z重置」). Pure helpers, no DOM, so node tests load them.

const TIME = /(?<![A-Za-z0-9-])(?:(\d{4})-)?(\d{2})-(\d{2})([T ])(\d{2}):(\d{2})(?::(\d{2})(?:[.,]\d{1,9})?)?(?:(Z|[+-]\d{2}:?\d{2})(?![\d:])(?: ?(?:UTC|GMT))?| ?(UTC|GMT))(?![A-Za-z0-9])/gu;

// findZonedTimes returns [{text, start, end, ms, offset}] (offset in minutes
// east of UTC) for every valid zoned time in text.
export function findZonedTimes(text, now = Date.now()) {
  const str = text ? String(text) : '';
  if (str.length < 12 || !str.includes(':') || !str.includes('-')) return [];
  const out = [];
  let cachedThisYear = null;
  for (const m of str.matchAll(TIME)) {
    const [, year, mo, d, sep, h, mi, sec, zone = 'Z'] = m, s = sec || '0';
    if (!year && sep !== 'T') continue;
    let offset = 0;
    if (zone !== 'Z') {
      // "2026-11-05 10:00-11:00" is a range, not a -11:00 offset.
      if (sep === ' ' && !sec) continue;
      const z = /^([+-])(\d{2}):?(\d{2})$/.exec(zone);
      if (+z[2] > 14 || +z[3] > 59) continue;
      offset = (z[1] === '-' ? -1 : 1) * (+z[2] * 60 + +z[3]);
    }
    if (+mo < 1 || +mo > 12 || +h > 23 || +mi > 59 || +s > 60) continue;
    const at = (y) => Date.UTC(y, +mo - 1, +d, +h, +mi, Math.min(+s, 59));
    let y;
    if (year) {
      y = +year;
    } else {
      if (cachedThisYear === null) cachedThisYear = new Date(now).getUTCFullYear();
      const thisYear = cachedThisYear;
      y = [thisYear - 1, thisYear, thisYear + 1].reduce((a, b) => (Math.abs(at(b) - now) < Math.abs(at(a) - now) ? b : a));
    }
    const wall = at(y);
    if (new Date(wall).getUTCDate() !== +d) continue; // 02-30 and the like
    out.push({ text: m[0], start: m.index, end: m.index + m[0].length, ms: wall - offset * 60000, offset });
  }
  return out;
}

const WEEK = '日一二三四五六';
const FORMATTER_CACHE = new Map(); // zone -> Intl.DateTimeFormat | null
const MINUTE_OFFSET_CACHE = new Map(); // zone -> Map(minuteBucket -> offsetMinutes)
const POST_SUBMINUTE_ERA_MS = 7e10; // 1972-03-21T09:46:40Z: 0 sub-minute IANA transitions after this

function formatterForZone(zone) {
  if (!zone || typeof zone !== 'string') return null;
  if (FORMATTER_CACHE.has(zone)) return FORMATTER_CACHE.get(zone);
  let fmt = null;
  try {
    fmt = new Intl.DateTimeFormat('en-US', {
      timeZone: zone, hourCycle: 'h23', year: 'numeric', month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit',
    });
  } catch { fmt = null; }
  if (FORMATTER_CACHE.size >= 64) FORMATTER_CACHE.delete(FORMATTER_CACHE.keys().next().value);
  FORMATTER_CACHE.set(zone, fmt);
  return fmt;
}

// zoneOffset is zone's offset from UTC at ms, in minutes; null for a zone
// the runtime does not know.
export function zoneOffset(zone, ms) {
  const t = Number(ms);
  if (!Number.isFinite(t)) return null;
  const fmt = formatterForZone(zone);
  if (!fmt) return null;
  const canBucket = t >= POST_SUBMINUTE_ERA_MS;
  const bucket = canBucket ? Math.floor(t / 60000) : 0;
  let zoneMap = null;
  if (canBucket) {
    zoneMap = MINUTE_OFFSET_CACHE.get(zone);
    if (zoneMap) {
      const hit = zoneMap.get(bucket);
      if (hit !== undefined) return hit;
    }
  }
  let parts;
  try {
    parts = fmt.formatToParts(t);
  } catch { return null; }
  let yr = 0, mo = 0, da = 0, hr = 0, mi = 0;
  for (let i = 0; i < parts.length; i++) {
    const p = parts[i];
    if (p.type === 'year') yr = +p.value;
    else if (p.type === 'month') mo = +p.value;
    else if (p.type === 'day') da = +p.value;
    else if (p.type === 'hour') hr = +p.value;
    else if (p.type === 'minute') mi = +p.value;
  }
  const wall = Date.UTC(yr, mo - 1, da, hr, mi);
  const off = Math.round((wall - Math.floor(t / 60000) * 60000) / 60000);
  if (canBucket) {
    if (!zoneMap) {
      if (MINUTE_OFFSET_CACHE.size >= 32) MINUTE_OFFSET_CACHE.delete(MINUTE_OFFSET_CACHE.keys().next().value);
      zoneMap = new Map();
      MINUTE_OFFSET_CACHE.set(zone, zoneMap);
    } else if (zoneMap.size >= 512) {
      zoneMap.delete(zoneMap.keys().next().value);
    }
    zoneMap.set(bucket, off);
  }
  return off;
}

function relative(ms, now) {
  const diff = ms - now, min = Math.floor(Math.abs(diff) / 60000), side = diff > 0 ? '后' : '前';
  if (min < 1) return '现在';
  if (min < 60) return `${min} 分钟${side}`;
  const h = Math.floor(min / 60);
  return h < 48 ? `${h} 小时${side}` : `${Math.floor(h / 24)} 天${side}`;
}

// zonedHint is the hover text for t in the user's zone:
// "= 11-04 01:45 周二（Asia/Shanghai，用户时区）· 3 小时后" ('' when the time
// is already written in that zone's offset, or the zone is unknown).
export function zonedHint(t, zone, now = Date.now()) {
  const offset = zone ? zoneOffset(zone, t.ms) : null;
  if (offset === null || offset === t.offset) return '';
  const local = new Date(t.ms + offset * 60000), p = (n) => String(n).padStart(2, '0');
  const nowOffset = zoneOffset(zone, now) ?? offset;
  const year = local.getUTCFullYear() === new Date(now + nowOffset * 60000).getUTCFullYear() ? '' : `${local.getUTCFullYear()}-`;
  const day = `${year}${p(local.getUTCMonth() + 1)}-${p(local.getUTCDate())} ${p(local.getUTCHours())}:${p(local.getUTCMinutes())} 周${WEEK[local.getUTCDay()]}`;
  return `= ${day}（${zone}，用户时区）· ${relative(t.ms, now)}`;
}
