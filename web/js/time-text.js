// One way to write a time (FT44-02). Pure helpers, no DOM, so node tests can
// load them with an injected now and zone.
//
// Calendar days are cut in the user's zone (US-07's caliber: the zone set in
// Settings, else the page's own). Until the page learns that zone it is ''
// here, which Intl reads as the page's zone.

let zone = '';
// setUserZone is called with loomd's user zone once the page knows it.
export function setUserZone(z) { zone = z || ''; }
export const userZone = () => zone;

const pad = (n) => String(n).padStart(2, '0');
const formats = new Map();
function format(z) {
  let f = formats.get(z);
  if (!f) {
    f = new Intl.DateTimeFormat('en-CA', {
      timeZone: z || undefined, hourCycle: 'h23',
      year: 'numeric', month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit', second: '2-digit',
    });
    formats.set(z, f);
  }
  return f;
}

// partsIn is d's wall clock in zone z as numbers.
function partsIn(d, z) {
  const p = {};
  for (const x of format(z).formatToParts(d)) if (x.type !== 'literal') p[x.type] = Number(x.value);
  return p;
}

const dateOf = (v) => {
  if (v === null || v === undefined || v === '') return null;
  const d = v instanceof Date ? v : new Date(v);
  return Number.isNaN(d.getTime()) ? null : d;
};
// dayNumber counts calendar days, so 「昨天」 is one less whatever the month.
const dayNumber = (p) => Math.floor(Date.UTC(p.year, p.month - 1, p.day) / 86400000);

// whenText: today 「14:02」, yesterday 「昨天 14:02」, this year
// 「11 月 4 日 14:02」, an earlier year 「2025-12-01」. Tomorrow (a scheduled
// run) is 「明天 14:02」. seconds adds :SS to the clock. '' for no time.
export function whenText(at, now = new Date(), { zone: z = zone, seconds = false } = {}) {
  const d = dateOf(at);
  if (!d) return '';
  const t = partsIn(d, z), n = partsIn(dateOf(now) || new Date(), z);
  const clock = clockOf(t, seconds);
  const days = dayNumber(t) - dayNumber(n);
  if (days === 0) return clock;
  if (days === -1) return `昨天 ${clock}`;
  if (days === 1) return `明天 ${clock}`;
  if (t.year === n.year) return `${t.month} 月 ${t.day} 日 ${clock}`;
  return `${t.year}-${pad(t.month)}-${pad(t.day)}`;
}

const clockOf = (t, seconds) => `${pad(t.hour)}:${pad(t.minute)}${seconds ? ':' + pad(t.second) : ''}`;

// clockText is the bare 「14:02」, for a place where the day is already
// known (a chart axis over the last hours). '' for no time.
export function clockText(at, { zone: z = zone, seconds = false } = {}) {
  const d = dateOf(at);
  return d ? clockOf(partsIn(d, z), seconds) : '';
}

// fullText is the complete time for a title: 「2026-11-05 19:10:23」; without
// seconds for a saved document.
export function fullText(at, { zone: z = zone, seconds = true } = {}) {
  const d = dateOf(at);
  if (!d) return '';
  const t = partsIn(d, z);
  return `${t.year}-${pad(t.month)}-${pad(t.day)} ${clockOf(t, seconds)}`;
}

// spanText is a length of time in its largest whole unit.
export function spanText(ms) {
  const min = Math.floor(Math.max(0, ms) / 60000);
  if (min < 1) return '不到 1 分钟';
  if (min < 60) return `${min} 分钟`;
  const h = Math.floor(min / 60);
  if (h < 24) return `${h} 小时`;
  return `${Math.floor(h / 24)} 天`;
}

// relText: 「刚刚 / N 分钟前 / N 小时前 / N 天前」. A future time reads 刚刚.
export function relText(at, now = new Date()) {
  const d = dateOf(at);
  if (!d) return '';
  const ms = (dateOf(now) || new Date()).getTime() - d.getTime();
  return ms < 60000 ? '刚刚' : `${spanText(ms)}前`;
}

// A question waiting longer than this is 「隔夜」 (FT44-01).
export const OVERNIGHT_MS = 8 * 3600 * 1000;

// waitText is how long a question has waited: 「等了 14 小时（昨天 19:10）」.
export function waitText(at, now = new Date(), opts) {
  const d = dateOf(at);
  if (!d) return '';
  return `等了 ${spanText((dateOf(now) || new Date()).getTime() - d.getTime())}（${whenText(d, now, opts)}）`;
}

export function overnight(at, now = new Date()) {
  const d = dateOf(at);
  return !!d && (dateOf(now) || new Date()).getTime() - d.getTime() > OVERNIGHT_MS;
}
